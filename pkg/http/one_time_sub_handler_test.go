package http

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/subscription/converter"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/lureiny/v2raymg/pkg/store"
	"github.com/lureiny/v2raymg/pkg/store/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type ottTestUserLister struct {
	mu    sync.RWMutex
	users map[string]*contracts.User
}

func newOTTTestUserLister(users ...*contracts.User) *ottTestUserLister {
	m := make(map[string]*contracts.User, len(users))
	for _, u := range users {
		m[u.Username] = u.Clone()
	}
	return &ottTestUserLister{users: m}
}

func (l *ottTestUserLister) ListUsersWithPasswd() map[string]string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make(map[string]string, len(l.users))
	for name, u := range l.users {
		out[name] = u.AuthToken
	}
	return out
}

func (l *ottTestUserLister) GetUser(name string) (*contracts.User, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	u, ok := l.users[name]
	if !ok {
		return nil, errors.New("user not found")
	}
	return u.Clone(), nil
}

func (l *ottTestUserLister) FindUserByToken(token string) *contracts.User {
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, u := range l.users {
		if u.AuthToken == token {
			return u.Clone()
		}
	}
	return nil
}

func (l *ottTestUserLister) update(name string, fn func(*contracts.User)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if u, ok := l.users[name]; ok {
		fn(u)
	}
}

type spyOneTimeSubTokenStore struct {
	base         store.OneTimeSubTokenStore
	consumeCalls atomic.Int64
}

func (s *spyOneTimeSubTokenStore) Create(rec *store.OneTimeSubTokenRecord, maxActivePerUser int, now int64) error {
	return s.base.Create(rec, maxActivePerUser, now)
}

func (s *spyOneTimeSubTokenStore) ListActiveByUser(username string, now int64) ([]*store.OneTimeSubTokenRecord, error) {
	return s.base.ListActiveByUser(username, now)
}

func (s *spyOneTimeSubTokenStore) DeleteByID(id, username string) error {
	return s.base.DeleteByID(id, username)
}

func (s *spyOneTimeSubTokenStore) Consume(tokenHash string, now int64) (string, bool, error) {
	s.consumeCalls.Add(1)
	return s.base.Consume(tokenHash, now)
}

func openOTTStoreManager(t *testing.T, dbPath string) *store.StoreManager {
	t.Helper()
	mgr, err := store.NewStoreManager(dbPath, migrations.All)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func doOTTJSONRequest(t *testing.T, client *http.Client, method, rawURL string, headers map[string]string, body string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, reader)
	require.NoError(t, err)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, data
}

func createOTT(t *testing.T, client *http.Client, baseURL, jwt, body string) (id, rawToken string, expiresAt int64) {
	t.Helper()
	code, data := doOTTJSONRequest(t, client, http.MethodPost, baseURL+"/api/sub/once", map[string]string{
		"Authorization": "Bearer " + jwt,
	}, body)
	require.Equal(t, http.StatusOK, code, "POST /api/sub/once body=%s", string(data))
	var rsp struct {
		Code      int    `json:"code"`
		Msg       string `json:"msg"`
		ID        string `json:"id"`
		Token     string `json:"token"`
		SubPath   string `json:"sub_path"`
		ExpiresAt int64  `json:"expires_at"`
	}
	require.NoError(t, json.Unmarshal(data, &rsp))
	require.Equal(t, 0, rsp.Code)
	require.Equal(t, "ok", rsp.Msg)
	require.NotEmpty(t, rsp.ID)
	require.True(t, strings.HasPrefix(rsp.Token, OneTimeSubTokenPrefix), "token=%q", rsp.Token)
	require.Equal(t, "/sub?token="+rsp.Token, rsp.SubPath)
	return rsp.ID, rsp.Token, rsp.ExpiresAt
}

func TestOneTimeSub_AuthAndSelfIsolation(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ott.db")
	storeMgr := openOTTStoreManager(t, dbPath)
	ul := newOTTTestUserLister(
		&contracts.User{Username: "alice", AuthToken: "alice-normal-token", Role: "normal"},
		&contracts.User{Username: "boss", AuthToken: "boss-normal-token", Role: "admin"},
		&contracts.User{Username: "gone", AuthToken: "gone-normal-token", Role: "normal", DeletionState: contracts.DeletionStateDeleting},
		&contracts.User{Username: "stale", AuthToken: "stale-normal-token", Role: "normal", ExpiryTime: time.Now().Add(-time.Hour)},
	)
	s, ts, _, _ := setupSubTestHTTPServer(t, "ott-auth-cluster", ul)
	aliceJWT := makeJWT(t, s, "alice", "normal")
	adminJWT := makeJWT(t, s, "boss", "admin")
	missingJWT := makeJWT(t, s, "nobody", "normal")
	deletingJWT := makeJWT(t, s, "gone", "normal")
	expiredJWT := makeJWT(t, s, "stale", "normal")
	client := ts.Client()

	// Store not configured -> 500 on all 3 endpoints.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/sub/once"},
		{http.MethodGet, "/api/sub/once"},
		{http.MethodDelete, "/api/sub/once/any-id"},
	} {
		code, data := doOTTJSONRequest(t, client, tc.method, ts.URL+tc.path, map[string]string{
			"Authorization": "Bearer " + aliceJWT,
		}, "")
		assert.Equal(t, http.StatusInternalServerError, code, "%s %s body=%s", tc.method, tc.path, string(data))
	}

	s.SetOneTimeSubTokenStore(storeMgr.OneTimeSubTokenStore())

	// X-Token rejected with 401 on all 3 endpoints.
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/sub/once"},
		{http.MethodGet, "/api/sub/once"},
		{http.MethodDelete, "/api/sub/once/any-id"},
	} {
		code, data := doOTTJSONRequest(t, client, tc.method, ts.URL+tc.path, map[string]string{
			"X-Token": s.token,
		}, "")
		assert.Equal(t, http.StatusUnauthorized, code, "%s %s body=%s", tc.method, tc.path, string(data))
		assert.Contains(t, string(data), "JWT required")
	}

	// Empty list serializes as [] (never null).
	code, data := doOTTJSONRequest(t, client, http.MethodGet, ts.URL+"/api/sub/once", map[string]string{
		"Authorization": "Bearer " + adminJWT,
	}, "")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, string(data), `"tokens":[]`)

	// Missing / deleting / expired users rejected on POST /api/sub/once.
	code, _ = doOTTJSONRequest(t, client, http.MethodPost, ts.URL+"/api/sub/once", map[string]string{
		"Authorization": "Bearer " + missingJWT,
	}, "")
	assert.Equal(t, http.StatusNotFound, code)

	code, _ = doOTTJSONRequest(t, client, http.MethodPost, ts.URL+"/api/sub/once", map[string]string{
		"Authorization": "Bearer " + deletingJWT,
	}, "")
	assert.Equal(t, http.StatusForbidden, code)

	code, _ = doOTTJSONRequest(t, client, http.MethodPost, ts.URL+"/api/sub/once", map[string]string{
		"Authorization": "Bearer " + expiredJWT,
	}, "")
	assert.Equal(t, http.StatusForbidden, code)

	// Alice creates her own token.
	aliceID, aliceToken, _ := createOTT(t, client, ts.URL, aliceJWT, "")

	// Alice's list exposes metadata only (no plaintext token, no token_hash).
	code, data = doOTTJSONRequest(t, client, http.MethodGet, ts.URL+"/api/sub/once", map[string]string{
		"Authorization": "Bearer " + aliceJWT,
	}, "")
	require.Equal(t, http.StatusOK, code)
	assert.NotContains(t, string(data), aliceToken)
	assert.NotContains(t, string(data), hashOneTimeSubToken(aliceToken))
	assert.NotContains(t, string(data), "token_hash")
	var listRsp struct {
		Tokens []oneTimeSubTokenItem `json:"tokens"`
	}
	require.NoError(t, json.Unmarshal(data, &listRsp))
	require.Len(t, listRsp.Tokens, 1)
	assert.Equal(t, aliceID, listRsp.Tokens[0].ID)
	assert.Equal(t, aliceToken[:12], listRsp.Tokens[0].TokenPrefix)

	// Admin JWT passing {"username":"alice","target":"all"} MUST still operate only on boss.
	adminID, adminToken, _ := createOTT(t, client, ts.URL, adminJWT, `{"username":"alice","target":"all","ttl":600}`)
	require.NotEqual(t, aliceToken, adminToken)

	// Admin JWT list shows ONLY boss's token, never alice's (even with ?username=alice&target=all).
	code, data = doOTTJSONRequest(t, client, http.MethodGet, ts.URL+"/api/sub/once?username=alice&target=all", map[string]string{
		"Authorization": "Bearer " + adminJWT,
	}, "")
	require.Equal(t, http.StatusOK, code)
	require.NoError(t, json.Unmarshal(data, &listRsp))
	require.Len(t, listRsp.Tokens, 1)
	assert.Equal(t, adminID, listRsp.Tokens[0].ID)
	assert.NotContains(t, string(data), aliceID)

	// Alice still sees only her own token.
	code, data = doOTTJSONRequest(t, client, http.MethodGet, ts.URL+"/api/sub/once", map[string]string{
		"Authorization": "Bearer " + aliceJWT,
	}, "")
	require.Equal(t, http.StatusOK, code)
	require.NoError(t, json.Unmarshal(data, &listRsp))
	require.Len(t, listRsp.Tokens, 1)
	assert.Equal(t, aliceID, listRsp.Tokens[0].ID)

	// Admin JWT cannot delete alice's token -> 404.
	code, _ = doOTTJSONRequest(t, client, http.MethodDelete, ts.URL+"/api/sub/once/"+aliceID, map[string]string{
		"Authorization": "Bearer " + adminJWT,
	}, "")
	assert.Equal(t, http.StatusNotFound, code)

	// Admin JWT can delete its own token -> 200.
	code, _ = doOTTJSONRequest(t, client, http.MethodDelete, ts.URL+"/api/sub/once/"+adminID, map[string]string{
		"Authorization": "Bearer " + adminJWT,
	}, "")
	assert.Equal(t, http.StatusOK, code)
}

func TestOneTimeSub_TTLAndLimitAndPrune(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ott-limit.db")
	storeMgr := openOTTStoreManager(t, dbPath)
	ul := newOTTTestUserLister(
		&contracts.User{Username: "alice", AuthToken: "alice-tok", Role: "normal"},
	)
	s, ts, _, _ := setupSubTestHTTPServer(t, "ott-ttl-cluster", ul)
	s.SetOneTimeSubTokenStore(storeMgr.OneTimeSubTokenStore())
	jwt := makeJWT(t, s, "alice", "normal")
	client := ts.Client()

	// Default TTL (~24h) for empty, whitespace-only, null body, and {"ttl":null}.
	for _, body := range []string{"", "   \n\t ", "null", `{"ttl":null}`} {
		before := time.Now().Unix()
		id, _, exp := createOTT(t, client, ts.URL, jwt, body)
		after := time.Now().Unix()
		assert.GreaterOrEqual(t, exp, before+defaultOneTimeSubTokenTTL)
		assert.LessOrEqual(t, exp, after+defaultOneTimeSubTokenTTL)
		code, _ := doOTTJSONRequest(t, client, http.MethodDelete, ts.URL+"/api/sub/once/"+id, map[string]string{
			"Authorization": "Bearer " + jwt,
		}, "")
		require.Equal(t, http.StatusOK, code)
	}

	// Explicit ttl=0 -> expires_at=0 (never expires).
	id0, _, exp0 := createOTT(t, client, ts.URL, jwt, `{"ttl":0}`)
	assert.Equal(t, int64(0), exp0)
	code, _ := doOTTJSONRequest(t, client, http.MethodDelete, ts.URL+"/api/sub/once/"+id0, map[string]string{
		"Authorization": "Bearer " + jwt,
	}, "")
	require.Equal(t, http.StatusOK, code)

	// Explicit ttl=60.
	before := time.Now().Unix()
	id60, _, exp60 := createOTT(t, client, ts.URL, jwt, `{"ttl":60}`)
	after := time.Now().Unix()
	assert.GreaterOrEqual(t, exp60, before+60)
	assert.LessOrEqual(t, exp60, after+60)
	code, _ = doOTTJSONRequest(t, client, http.MethodDelete, ts.URL+"/api/sub/once/"+id60, map[string]string{
		"Authorization": "Bearer " + jwt,
	}, "")
	require.Equal(t, http.StatusOK, code)

	// Invalid TTLs / malformed JSON / overflow -> 400.
	for _, badBody := range []string{
		`{"ttl":-1}`,
		`{bad`,
		`{"ttl":"60"}`,
		`{"ttl":60} trailing`,
		fmt.Sprintf(`{"ttl":%d}`, int64(math.MaxInt64)),
	} {
		code, data := doOTTJSONRequest(t, client, http.MethodPost, ts.URL+"/api/sub/once", map[string]string{
			"Authorization": "Bearer " + jwt,
		}, badBody)
		assert.Equal(t, http.StatusBadRequest, code, "body=%q resp=%s", badBody, string(data))
	}

	// Create 20 active tokens -> all succeed; 21st -> 400.
	var ids []string
	for i := 0; i < maxActiveOneTimeSubTokensPerUser; i++ {
		id, _, _ := createOTT(t, client, ts.URL, jwt, `{"ttl":3600}`)
		ids = append(ids, id)
	}
	code, data := doOTTJSONRequest(t, client, http.MethodPost, ts.URL+"/api/sub/once", map[string]string{
		"Authorization": "Bearer " + jwt,
	}, `{"ttl":3600}`)
	require.Equal(t, http.StatusBadRequest, code, "expected 400 on 21st token, got body=%s", string(data))
	assert.Contains(t, string(data), "limit reached")

	// Delete 1 active token and insert 1 already-expired row (total 20 rows in DB).
	code, _ = doOTTJSONRequest(t, client, http.MethodDelete, ts.URL+"/api/sub/once/"+ids[0], map[string]string{
		"Authorization": "Bearer " + jwt,
	}, "")
	require.Equal(t, http.StatusOK, code)
	past := time.Now().Unix() - 100
	err := storeMgr.OneTimeSubTokenStore().Create(&store.OneTimeSubTokenRecord{
		ID:          "expired-seed-id",
		Username:    "alice",
		TokenHash:   hashOneTimeSubToken("ott_expired_seed_token"),
		TokenPrefix: "ott_expired_",
		CreatedAt:   past,
		ExpiresAt:   past + 10,
	}, maxActiveOneTimeSubTokensPerUser, past)
	require.NoError(t, err)

	// New creation must auto-prune the expired row and succeed (20 active total).
	newID, _, _ := createOTT(t, client, ts.URL, jwt, `{"ttl":3600}`)
	assert.NotEmpty(t, newID)

	code, data = doOTTJSONRequest(t, client, http.MethodGet, ts.URL+"/api/sub/once", map[string]string{
		"Authorization": "Bearer " + jwt,
	}, "")
	require.Equal(t, http.StatusOK, code)
	var listRsp struct {
		Tokens []oneTimeSubTokenItem `json:"tokens"`
	}
	require.NoError(t, json.Unmarshal(data, &listRsp))
	assert.Len(t, listRsp.Tokens, maxActiveOneTimeSubTokensPerUser)
	assert.NotContains(t, string(data), "expired-seed-id")
}

func TestOneTimeSub_SubConsume_BurnOnAuth_Revoke_AndConcurrency(t *testing.T) {
	converter.SetClashTemplateURLs(nil)

	dbPath := filepath.Join(t.TempDir(), "ott-sub.db")
	storeMgr := openOTTStoreManager(t, dbPath)
	spyStore := &spyOneTimeSubTokenStore{base: storeMgr.OneTimeSubTokenStore()}

	ul := newOTTTestUserLister(
		&contracts.User{Username: "alice", AuthToken: "alice-permanent-token", Role: "normal"},
	)
	s, ts, _, rpcSrv := setupSubTestHTTPServer(t, "ott-sub-cluster", ul)
	s.SetOneTimeSubTokenStore(spyStore)
	rpcSrv.rsp = &proto.GetSubRsp{
		Uris: []string{"hy2://pw@127.0.0.1:443?sni=example.com#node-a"},
	}
	jwt := makeJWT(t, s, "alice", "normal")
	client := ts.Client()

	getSub := func(params url.Values) (int, string) {
		t.Helper()
		resp, err := client.Get(ts.URL + "/sub?" + params.Encode())
		require.NoError(t, err)
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(b)
	}

	// 1. Happy path base64: 1st succeeds, 2nd returns invalid user.
	_, tok1, _ := createOTT(t, client, ts.URL, jwt, `{"ttl":600}`)
	code, body := getSub(url.Values{"token": {tok1}})
	require.Equal(t, http.StatusOK, code)
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body))
	require.NoError(t, err, "body=%q", body)
	assert.Contains(t, string(decoded), "hy2://pw@127.0.0.1:443")

	code, body = getSub(url.Values{"token": {tok1}})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "invalid user", body)

	// 2. Happy path Clash: 1st succeeds, 2nd returns invalid user.
	_, tokClash, _ := createOTT(t, client, ts.URL, jwt, `{"ttl":600}`)
	code, body = getSub(url.Values{"token": {tokClash}, "client": {"clash"}})
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "proxies:")

	code, body = getSub(url.Values{"token": {tokClash}, "client": {"clash"}})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "invalid user", body)

	// 3. Burn-on-auth even when downstream /sub fails with 500.
	_, tokFail, _ := createOTT(t, client, ts.URL, jwt, `{"ttl":600}`)
	code, body = getSub(url.Values{
		"token":        {tokFail},
		"client":       {"clash"},
		"template_url": {"http://127.0.0.1:1/bad.yaml"},
	})
	require.Equal(t, http.StatusInternalServerError, code, "body=%s", body)

	code, body = getSub(url.Values{"token": {tokFail}})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "invalid user", body)

	// 4. Deleting user: /sub returns invalid user AND permanently burns token.
	_, tokDelUser, _ := createOTT(t, client, ts.URL, jwt, `{"ttl":600}`)
	ul.update("alice", func(u *contracts.User) { u.MarkDeleting() })
	code, body = getSub(url.Values{"token": {tokDelUser}})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "invalid user", body)
	ul.update("alice", func(u *contracts.User) { u.MarkActive() })
	code, body = getSub(url.Values{"token": {tokDelUser}})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "invalid user", body)

	// 5. Expired user: /sub returns invalid user AND permanently burns token.
	_, tokExpUser, _ := createOTT(t, client, ts.URL, jwt, `{"ttl":600}`)
	ul.update("alice", func(u *contracts.User) { u.ExpiryTime = time.Now().Add(-time.Minute) })
	code, body = getSub(url.Values{"token": {tokExpUser}})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "invalid user", body)
	ul.update("alice", func(u *contracts.User) { u.ExpiryTime = time.Time{} })
	code, body = getSub(url.Values{"token": {tokExpUser}})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "invalid user", body)

	// 6. Revoked via DELETE /api/sub/once/:id -> subsequent /sub returns invalid user.
	revID, tokRev, _ := createOTT(t, client, ts.URL, jwt, `{"ttl":600}`)
	delCode, _ := doOTTJSONRequest(t, client, http.MethodDelete, ts.URL+"/api/sub/once/"+revID, map[string]string{
		"Authorization": "Bearer " + jwt,
	}, "")
	require.Equal(t, http.StatusOK, delCode)
	code, body = getSub(url.Values{"token": {tokRev}})
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "invalid user", body)

	// 7. Concurrent GET /sub?token=ott_... (10 goroutines): strictly 1 succeeds, 9 get invalid user.
	_, tokRace, _ := createOTT(t, client, ts.URL, jwt, `{"ttl":600}`)
	const workers = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	var okCount, invalidCount, otherCount atomic.Int64
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp, reqErr := client.Get(ts.URL + "/sub?token=" + url.QueryEscape(tokRace))
			if reqErr != nil {
				otherCount.Add(1)
				return
			}
			defer resp.Body.Close()
			raw, readErr := io.ReadAll(resp.Body)
			if readErr != nil || resp.StatusCode != http.StatusOK {
				otherCount.Add(1)
				return
			}
			if string(raw) == "invalid user" {
				invalidCount.Add(1)
				return
			}
			dec, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
			if decErr == nil && bytes.Contains(dec, []byte("hy2://pw@127.0.0.1:443")) {
				okCount.Add(1)
				return
			}
			otherCount.Add(1)
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, int64(1), okCount.Load(), "exactly 1 concurrent request must succeed")
	assert.Equal(t, int64(workers-1), invalidCount.Load(), "all other concurrent requests must get invalid user")
	assert.Equal(t, int64(0), otherCount.Load(), "unexpected errors or bodies")

	// 8. Normal auth_token bypasses oneTimeSubTokenStore completely and stays reusable.
	beforeConsume := spyStore.consumeCalls.Load()
	for i := 0; i < 3; i++ {
		code, body = getSub(url.Values{"token": {"alice-permanent-token"}})
		require.Equal(t, http.StatusOK, code)
		dec, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(body))
		require.NoError(t, decErr)
		assert.Contains(t, string(dec), "hy2://pw@127.0.0.1:443")
	}
	assert.Equal(t, beforeConsume, spyStore.consumeCalls.Load(), "normal auth_token must not touch oneTimeSubTokenStore")
}

func TestOneTimeSub_PersistenceAcrossReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "ott-persist.db")
	ul := newOTTTestUserLister(
		&contracts.User{Username: "alice", AuthToken: "alice-tok", Role: "normal"},
	)

	// Server 1 creates a token and closes its SQLite store.
	storeMgr1, err := store.NewStoreManager(dbPath, migrations.All)
	require.NoError(t, err)
	s1, ts1, _, _ := setupSubTestHTTPServer(t, "ott-persist-1", ul)
	s1.SetOneTimeSubTokenStore(storeMgr1.OneTimeSubTokenStore())
	jwt := makeJWT(t, s1, "alice", "normal")
	id, rawToken, _ := createOTT(t, ts1.Client(), ts1.URL, jwt, `{"ttl":3600}`)
	require.NoError(t, storeMgr1.Close())

	// Server 2 reopens the same SQLite file and observes/consumes the token.
	storeMgr2 := openOTTStoreManager(t, dbPath)
	s2, ts2, _, rpcSrv2 := setupSubTestHTTPServer(t, "ott-persist-2", ul)
	s2.SetOneTimeSubTokenStore(storeMgr2.OneTimeSubTokenStore())
	rpcSrv2.rsp = &proto.GetSubRsp{
		Uris: []string{"hy2://pw@127.0.0.1:443?sni=example.com#node-a"},
	}

	code, data := doOTTJSONRequest(t, ts2.Client(), http.MethodGet, ts2.URL+"/api/sub/once", map[string]string{
		"Authorization": "Bearer " + jwt,
	}, "")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, string(data), id)
	assert.NotContains(t, string(data), rawToken)

	resp1, err := ts2.Client().Get(ts2.URL + "/sub?token=" + url.QueryEscape(rawToken))
	require.NoError(t, err)
	defer resp1.Body.Close()
	body1, err := io.ReadAll(resp1.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp1.StatusCode)
	dec, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(body1)))
	require.NoError(t, err)
	assert.Contains(t, string(dec), "hy2://pw@127.0.0.1:443")

	resp2, err := ts2.Client().Get(ts2.URL + "/sub?token=" + url.QueryEscape(rawToken))
	require.NoError(t, err)
	defer resp2.Body.Close()
	body2, err := io.ReadAll(resp2.Body)
	require.NoError(t, err)
	assert.Equal(t, "invalid user", string(body2))

	code, data = doOTTJSONRequest(t, ts2.Client(), http.MethodGet, ts2.URL+"/api/sub/once", map[string]string{
		"Authorization": "Bearer " + jwt,
	}, "")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, string(data), `"tokens":[]`)
}
