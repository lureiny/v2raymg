package client

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/lureiny/v2raymg/cmd/cli/common"
	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
)

// Login calls POST /login and returns the JWT token string and its Unix expiry timestamp.
func Login(host, username, password string) (token string, expire int64, err error) {
	var loginResp struct {
		Token  string `json:"token"`
		Expire int64  `json:"expire"`
	}
	cb := func(resp *http.Response) error {
		if resp.StatusCode != 200 {
			return fmt.Errorf("login failed: HTTP %d", resp.StatusCode)
		}
		d, e := readBody(resp)
		if e != nil {
			return e
		}
		return json.Unmarshal(d, &loginResp)
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.Login)
	body := map[string]interface{}{
		"username": username,
		"password": password,
	}
	err = DoPostRequest(reqUrl, "", body, getCallBackFunc(cb))
	return loginResp.Token, loginResp.Expire, err
}

func getCallBackFunc(fn func(resp *http.Response) error) HttpCallback {
	return func(r *http.Response, err error) error {
		if err != nil {
			return err
		}
		// Reject non-2xx responses here, at the one entry point every wrapper
		// shares, so a 4xx/5xx error body is never mistaken for a successful
		// result. Business errors are carried in a 200 body (code!=0) and are
		// left untouched.
		if r.StatusCode < 200 || r.StatusCode >= 300 {
			body, _ := readBody(r) // consumes+closes the body; only on the error path
			return unexpectedHTTPStatus(r, body)
		}
		return fn(r)
	}
}

func readBody(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

func unexpectedHTTPStatus(resp *http.Response, body []byte) error {
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
}

// ListNode returns nodes keyed by name. Server returns a slice, so we convert.
func ListNode(host, token string) (map[string]*cluster.Node, error) {
	nodeList := []*cluster.Node{}
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return unexpectedHTTPStatus(resp, d)
		}
		return json.Unmarshal(d, &nodeList)
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.ListNodeURI)
	err := DoGetRequest(reqUrl, token, nil, getCallBackFunc(cb))
	if err != nil {
		return nil, err
	}
	result := make(map[string]*cluster.Node, len(nodeList))
	for _, n := range nodeList {
		result[n.GetName()] = n
	}
	return result, nil
}

func ListCert(host, token, target string) (map[string][]*proto.Cert, error) {
	certList := map[string][]*proto.Cert{}
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return unexpectedHTTPStatus(resp, d)
		}
		return json.Unmarshal(d, &certList)
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.ListCert)
	err := DoGetRequest(reqUrl, token, map[string]interface{}{
		"target": target,
	}, getCallBackFunc(cb))
	return certList, err
}

func ApplyCert(host, token, target, domain string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.ApplyCert)
	body := map[string]interface{}{
		"target": target,
		"domain": domain,
	}
	err := DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// ChainTargetSpec identifies a cluster-internal exit node inbound to use as a
// chained proxy downstream.
type ChainTargetSpec struct {
	Node         string `json:"node"`
	Container    string `json:"container"`
	Inbound      string `json:"inbound"`
	HostOverride string `json:"host_override,omitempty"`
}

// FastAddInboundRequest holds all parameters for the FastAddInbound API call.
type FastAddInboundRequest struct {
	Target             string
	Tag                string
	Protocol           string
	Stream             string
	Transport          string
	Domain             string
	IsXtls             bool
	Port               int
	Container          string
	Security           string
	RealityTarget      string
	RealityServerNames []string
	RealityShortIDs    []string
	// Generic
	SkipCertVerify  bool
	SelfSigned      bool
	SniffingEnabled bool
	CertFile        string
	KeyFile         string
	ExtraParams     map[string]string
	// Shadowsocks plugin
	Plugin         string
	PluginMode     string
	PluginHost     string
	PluginPath     string
	PluginPassword string
	PluginVersion  string
	PluginTLS      bool
	// Hysteria2
	Obfs                  string
	ObfsPassword          string
	Up                    string
	Down                  string
	Masquerade            string
	IgnoreClientBandwidth bool
	// TUIC
	CongestionController string
	UDPRelayMode         string
	ZeroRTTHandshake     bool
	HeartbeatInterval    string
	DisableSNI           bool
	// AnyTLS
	PaddingScheme                   string
	IdleSessionCheckIntervalSeconds int
	IdleSessionTimeoutSeconds       int
	MinIdleSession                  int
	// Chain & inbound group isolation
	InboundType string
	ChainURI    string
	ChainTarget *ChainTargetSpec
	OutboundTag string
	Groups      []string
	Remark      string
	// Per-inbound aggregate bandwidth limits (bytes/sec; 0 = unlimited)
	UploadBps   int64
	DownloadBps int64
}

func FastAddInbound(host, token string, req *FastAddInboundRequest) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.FastAddInbound)
	body := map[string]interface{}{
		"target":                              req.Target,
		"tag":                                 req.Tag,
		"protocol":                            req.Protocol,
		"domain":                              req.Domain,
		"is_xtls":                             req.IsXtls,
		"port":                                req.Port,
		"container":                           req.Container,
		"security":                            req.Security,
		"reality_target":                      req.RealityTarget,
		"reality_server_names":                req.RealityServerNames,
		"reality_short_ids":                   req.RealityShortIDs,
		"skip_cert_verify":                    req.SkipCertVerify,
		"self_signed":                         req.SelfSigned,
		"sniffing_enabled":                    req.SniffingEnabled,
		"plugin_tls":                          req.PluginTLS,
		"ignore_client_bandwidth":             req.IgnoreClientBandwidth,
		"zero_rtt_handshake":                  req.ZeroRTTHandshake,
		"disable_sni":                         req.DisableSNI,
		"idle_session_check_interval_seconds": req.IdleSessionCheckIntervalSeconds,
		"idle_session_timeout_seconds":        req.IdleSessionTimeoutSeconds,
		"min_idle_session":                    req.MinIdleSession,
	}
	if req.Transport != "" {
		body["transport"] = req.Transport
	}
	if req.Stream != "" {
		body["stream"] = req.Stream
	}
	var extraParams map[string]string
	if len(req.ExtraParams) > 0 {
		extraParams = make(map[string]string, len(req.ExtraParams)+2)
		for k, v := range req.ExtraParams {
			extraParams[k] = v
		}
	}
	if req.CertFile != "" {
		if extraParams == nil {
			extraParams = make(map[string]string, 2)
		}
		if _, exists := extraParams["cert_file"]; !exists {
			extraParams["cert_file"] = req.CertFile
		}
	}
	if req.KeyFile != "" {
		if extraParams == nil {
			extraParams = make(map[string]string, 2)
		}
		if _, exists := extraParams["key_file"]; !exists {
			extraParams["key_file"] = req.KeyFile
		}
	}
	if len(extraParams) > 0 {
		body["extra_params"] = extraParams
	}
	// Only include string/int fields when non-empty/non-zero to keep request clean.
	if req.Plugin != "" {
		body["plugin"] = req.Plugin
	}
	if req.PluginMode != "" {
		body["plugin_mode"] = req.PluginMode
	}
	if req.PluginHost != "" {
		body["plugin_host"] = req.PluginHost
	}
	if req.PluginPath != "" {
		body["plugin_path"] = req.PluginPath
	}
	if req.PluginPassword != "" {
		body["plugin_password"] = req.PluginPassword
	}
	if req.PluginVersion != "" {
		body["plugin_version"] = req.PluginVersion
	}
	if req.Obfs != "" {
		body["obfs"] = req.Obfs
	}
	if req.ObfsPassword != "" {
		body["obfs_password"] = req.ObfsPassword
	}
	if req.Up != "" {
		body["up"] = req.Up
	}
	if req.Down != "" {
		body["down"] = req.Down
	}
	if req.Masquerade != "" {
		body["masquerade"] = req.Masquerade
	}
	if req.CongestionController != "" {
		body["congestion_controller"] = req.CongestionController
	}
	if req.UDPRelayMode != "" {
		body["udp_relay_mode"] = req.UDPRelayMode
	}
	if req.HeartbeatInterval != "" {
		body["heartbeat_interval"] = req.HeartbeatInterval
	}
	if req.PaddingScheme != "" {
		body["padding_scheme"] = req.PaddingScheme
	}
	if req.InboundType != "" {
		body["inbound_type"] = req.InboundType
	}
	if req.ChainURI != "" {
		body["chain_uri"] = req.ChainURI
	}
	if req.ChainTarget != nil {
		body["chain_target"] = req.ChainTarget
	}
	if req.OutboundTag != "" {
		body["outbound_tag"] = req.OutboundTag
	}
	if len(req.Groups) > 0 {
		body["groups"] = req.Groups
	}
	if req.Remark != "" {
		body["remark"] = req.Remark
	}
	if req.UploadBps != 0 {
		body["upload_bps"] = req.UploadBps
	}
	if req.DownloadBps != 0 {
		body["download_bps"] = req.DownloadBps
	}
	err := DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

func AddUser(host, token, target, userName, password string, expire, ttl int,
	role, group string, uploadBps, downloadBps int64, maxClients, recycleDelaySec, drainSec int) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.User)
	body := map[string]interface{}{
		"target":                   target,
		"user":                     userName,
		"pwd":                      password,
		"expire":                   expire,
		"ttl":                      ttl,
		"role":                     role,
		"group":                    group,
		"upload_bps":               uploadBps,
		"download_bps":             downloadBps,
		"max_clients":              maxClients,
		"client_recycle_delay_sec": recycleDelaySec,
		"client_drain_sec":         drainSec,
	}
	err := DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

func UpdateUser(host, token, target, userName, password string, expire, ttl int,
	role string, uploadBps, downloadBps int64, maxClients, recycleDelaySec, drainSec int, group string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.User)
	body := map[string]interface{}{
		"target":                   target,
		"user":                     userName,
		"pwd":                      password,
		"expire":                   expire,
		"ttl":                      ttl,
		"role":                     role,
		"upload_bps":               uploadBps,
		"download_bps":             downloadBps,
		"max_clients":              maxClients,
		"client_recycle_delay_sec": recycleDelaySec,
		"client_drain_sec":         drainSec,
		"group":                    group,
	}
	err := DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

func DeleteUser(host, token, target, userName string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.User)
	body := map[string]interface{}{
		"target": target,
		"user":   userName,
	}
	err := DoDeleteRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

func ResetUser(host, token, target, userName string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.UserReset)
	body := map[string]interface{}{
		"target": target,
		"user":   userName,
	}
	err := DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

func ListUser(host, token, target string) (map[string][]*proto.User, error) {
	users := map[string][]*proto.User{}
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		return json.Unmarshal(d, &users)
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.User)
	err := DoGetRequest(reqUrl, token, map[string]interface{}{
		"target": target,
	}, getCallBackFunc(cb))
	if err != nil {
		return nil, err
	}
	return users, nil
}

func ListAllUsers(host, token, target string) (map[string][]*proto.User, error) {
	users := map[string][]*proto.User{}
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		return json.Unmarshal(d, &users)
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.User)
	err := DoGetRequest(reqUrl, token, map[string]interface{}{
		"target": target,
	}, getCallBackFunc(cb))
	if err != nil {
		return nil, err
	}
	return users, nil
}

func AddInBound(host, token, target, boundRawString string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.Inbound)
	body := map[string]interface{}{
		"target":           target,
		"bound_raw_string": boundRawString,
	}
	err := DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

func GetInBound(host, token, target, srcTag, containerType string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	params := map[string]interface{}{
		"target":  target,
		"src_tag": srcTag,
	}
	if ct := strings.TrimSpace(containerType); ct != "" {
		params["container"] = ct
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.Inbound)
	err := DoGetRequest(reqUrl, token, params, getCallBackFunc(cb))
	return result, err
}

// ListContainers calls GET /api/containers and returns the raw JSON response.
func ListContainers(host, token, target string, includeDisabled bool) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	target = strings.TrimSpace(target)
	if target == "" {
		target = "all"
	}
	params := map[string]interface{}{
		"target":           target,
		"include_disabled": includeDisabled,
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.Containers)
	err := DoGetRequest(reqUrl, token, params, getCallBackFunc(cb))
	return result, err
}

// SetContainerEnabled calls PUT /api/containers/:type to enable or disable a container.
func SetContainerEnabled(host, token, target, containerType string, enabled bool, config map[string]any) (string, error) {
	ct := strings.TrimSpace(containerType)
	if ct == "" {
		return "", fmt.Errorf("container type is required")
	}
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s/%s", host, common.Containers, url.PathEscape(ct))
	body := map[string]interface{}{
		"enabled": enabled,
	}
	if trimmedTarget := strings.TrimSpace(target); trimmedTarget != "" {
		body["target"] = trimmedTarget
	}
	if len(config) > 0 {
		body["config"] = config
	}
	err := DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

func UpdateProxy(host, token, target, versionTag string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.Update)
	body := map[string]interface{}{
		"target":      target,
		"version_tag": versionTag,
	}
	err := DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

func SetPingCheck(host, token, target string, enablePingCheck bool) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.PingCheck)
	body := map[string]interface{}{
		"target":            target,
		"enable_ping_check": enablePingCheck,
	}
	err := DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

func ListInbounds(host, token, target string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.Inbounds)
	err := DoGetRequest(reqUrl, token, map[string]interface{}{
		"target": target,
	}, getCallBackFunc(cb))
	return result, err
}

// ListInboundsStructured returns inbounds grouped by node name.
// The server returns map[nodeName][]InboundInfo (same shape as ListUser).
func ListInboundsStructured(host, token, target string) (map[string][]*proto.InboundInfo, error) {
	result := map[string][]*proto.InboundInfo{}
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		return json.Unmarshal(d, &result)
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.Inbounds)
	err := DoGetRequest(reqUrl, token, map[string]interface{}{
		"target": target,
	}, getCallBackFunc(cb))
	if err != nil {
		return nil, err
	}
	return result, nil
}

func DeleteInboundByName(host, token, target, container, name string, force, deleteOutbound bool) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.Inbounds)
	body := map[string]interface{}{
		"target":    target,
		"container": container,
		"name":      name,
	}
	if force {
		body["force"] = true
	}
	if deleteOutbound {
		body["delete_outbound"] = true
	}
	err := DoDeleteRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

func SetInboundGroups(host, token, target, container, name string, groups []string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	normalized := groups
	if normalized == nil {
		normalized = []string{}
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.InboundsGroups)
	body := map[string]interface{}{
		"target":    target,
		"container": container,
		"name":      name,
		"groups":    normalized,
	}
	err := DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// ChainTargetPayload identifies a cluster-internal exit node inbound to use as
// a chained standalone outbound downstream.
type ChainTargetPayload struct {
	Node         string `json:"node,omitempty"`
	NodeID       string `json:"node_id,omitempty"`
	Container    string `json:"container"`
	Inbound      string `json:"inbound"`
	HostOverride string `json:"host_override,omitempty"`
}

// OutboundRequest holds parameters for AddOutbound and UpdateOutbound calls.
type OutboundRequest struct {
	Target      string
	Container   string
	Tag         string
	URI         string
	ChainTarget *ChainTargetPayload
	Remark      string
}

func validateOutboundRequest(req *OutboundRequest) (container, tag, uri string, err error) {
	if req == nil {
		return "", "", "", fmt.Errorf("outbound request is required")
	}
	container = strings.TrimSpace(req.Container)
	if container == "" {
		return "", "", "", fmt.Errorf("container is required")
	}
	tag = strings.TrimSpace(req.Tag)
	if tag == "" {
		return "", "", "", fmt.Errorf("tag is required")
	}
	uri = strings.TrimSpace(req.URI)
	if uri != "" && req.ChainTarget != nil {
		return "", "", "", fmt.Errorf("uri and chain_target are mutually exclusive")
	}
	if uri == "" && req.ChainTarget == nil {
		return "", "", "", fmt.Errorf("either uri or chain_target is required")
	}
	return container, tag, uri, nil
}

// ListOutbounds calls GET /api/outbounds and returns the raw JSON response.
func ListOutbounds(host, token, target, container string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	target = strings.TrimSpace(target)
	if target == "" {
		target = "all"
	}
	params := map[string]interface{}{
		"target": target,
	}
	if ct := strings.TrimSpace(container); ct != "" {
		params["container"] = ct
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.Outbounds)
	err := DoGetRequest(reqUrl, token, params, getCallBackFunc(cb))
	return result, err
}

// AddOutbound calls POST /api/outbounds to create a standalone outbound.
func AddOutbound(host, token string, req *OutboundRequest) (string, error) {
	container, tag, uri, err := validateOutboundRequest(req)
	if err != nil {
		return "", err
	}
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.Outbounds)
	body := map[string]interface{}{
		"container": container,
		"tag":       tag,
	}
	if target := strings.TrimSpace(req.Target); target != "" {
		body["target"] = target
	}
	if uri != "" {
		body["uri"] = uri
	}
	if req.ChainTarget != nil {
		body["chain_target"] = req.ChainTarget
	}
	if remark := strings.TrimSpace(req.Remark); remark != "" {
		body["remark"] = remark
	}
	err = DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// UpdateOutbound calls PUT /api/outbounds/:tag to update a standalone outbound.
func UpdateOutbound(host, token string, req *OutboundRequest) (string, error) {
	container, tag, uri, err := validateOutboundRequest(req)
	if err != nil {
		return "", err
	}
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s/%s", host, common.Outbounds, url.PathEscape(tag))
	body := map[string]interface{}{
		"container": container,
	}
	if target := strings.TrimSpace(req.Target); target != "" {
		body["target"] = target
	}
	if uri != "" {
		body["uri"] = uri
	}
	if req.ChainTarget != nil {
		body["chain_target"] = req.ChainTarget
	}
	if remark := strings.TrimSpace(req.Remark); remark != "" {
		body["remark"] = remark
	}
	err = DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// DeleteOutbound calls DELETE /api/outbounds/:tag to remove a standalone outbound.
func DeleteOutbound(host, token, target, container, tag string) (string, error) {
	ct := strings.TrimSpace(container)
	if ct == "" {
		return "", fmt.Errorf("container is required")
	}
	trimmedTag := strings.TrimSpace(tag)
	if trimmedTag == "" {
		return "", fmt.Errorf("tag is required")
	}
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s/%s", host, common.Outbounds, url.PathEscape(trimmedTag))
	body := map[string]interface{}{
		"container": ct,
	}
	if trimmedTarget := strings.TrimSpace(target); trimmedTarget != "" {
		body["target"] = trimmedTarget
	}
	err := DoDeleteRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// RoutingRuleRequest holds parameters for AddRoutingRule and UpdateRoutingRule calls.
type RoutingRuleRequest struct {
	Target        string
	Container     string
	Tag           string
	Priority      *int32
	Enabled       *bool
	OutboundTag   string
	Inbounds      []string
	Domain        []string
	DomainSuffix  []string
	DomainKeyword []string
	IPCIDR        []string
	Ports         []string
	Network       string
	RemoteURL     string
	Remark        string
}

func validateRoutingRuleRequest(req *RoutingRuleRequest) (container, tag, outboundTag string, err error) {
	if req == nil {
		return "", "", "", fmt.Errorf("routing rule request is required")
	}
	container = strings.TrimSpace(req.Container)
	if container == "" {
		return "", "", "", fmt.Errorf("container is required")
	}
	tag = strings.TrimSpace(req.Tag)
	if tag == "" {
		return "", "", "", fmt.Errorf("tag is required")
	}
	outboundTag = strings.TrimSpace(req.OutboundTag)
	if outboundTag == "" {
		return "", "", "", fmt.Errorf("outbound_tag is required")
	}
	return container, tag, outboundTag, nil
}

func buildRoutingRuleBody(req *RoutingRuleRequest, container, tag, outboundTag string, includeTag bool) map[string]interface{} {
	body := map[string]interface{}{
		"container":    container,
		"outbound_tag": outboundTag,
	}
	if includeTag {
		body["tag"] = tag
	}
	if target := strings.TrimSpace(req.Target); target != "" {
		body["target"] = target
	}
	if req.Priority != nil {
		body["priority"] = *req.Priority
	}
	if req.Enabled != nil {
		body["enabled"] = *req.Enabled
	}
	if len(req.Inbounds) > 0 {
		body["inbounds"] = req.Inbounds
	}
	if len(req.Domain) > 0 {
		body["domain"] = req.Domain
	}
	if len(req.DomainSuffix) > 0 {
		body["domain_suffix"] = req.DomainSuffix
	}
	if len(req.DomainKeyword) > 0 {
		body["domain_keyword"] = req.DomainKeyword
	}
	if len(req.IPCIDR) > 0 {
		body["ip_cidr"] = req.IPCIDR
	}
	if len(req.Ports) > 0 {
		body["ports"] = req.Ports
	}
	if network := strings.TrimSpace(req.Network); network != "" {
		body["network"] = network
	}
	if remoteURL := strings.TrimSpace(req.RemoteURL); remoteURL != "" {
		body["remote_url"] = remoteURL
	}
	if remark := strings.TrimSpace(req.Remark); remark != "" {
		body["remark"] = remark
	}
	return body
}

// ListRoutingRules calls GET /api/routing/rules and returns the raw JSON response.
func ListRoutingRules(host, token, target, container string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	target = strings.TrimSpace(target)
	if target == "" {
		target = "all"
	}
	params := map[string]interface{}{
		"target": target,
	}
	if ct := strings.TrimSpace(container); ct != "" {
		params["container"] = ct
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.RoutingRules)
	err := DoGetRequest(reqUrl, token, params, getCallBackFunc(cb))
	return result, err
}

// AddRoutingRule calls POST /api/routing/rules to create a server-side routing rule.
func AddRoutingRule(host, token string, req *RoutingRuleRequest) (string, error) {
	container, tag, outboundTag, err := validateRoutingRuleRequest(req)
	if err != nil {
		return "", err
	}
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.RoutingRules)
	body := buildRoutingRuleBody(req, container, tag, outboundTag, true)
	err = DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// UpdateRoutingRule calls PUT /api/routing/rules/:tag to update a server-side routing rule.
func UpdateRoutingRule(host, token string, req *RoutingRuleRequest) (string, error) {
	container, tag, outboundTag, err := validateRoutingRuleRequest(req)
	if err != nil {
		return "", err
	}
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s/%s", host, common.RoutingRules, url.PathEscape(tag))
	body := buildRoutingRuleBody(req, container, tag, outboundTag, false)
	err = DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// DeleteRoutingRule calls DELETE /api/routing/rules/:tag to delete a server-side routing rule.
func DeleteRoutingRule(host, token, target, container, tag string) (string, error) {
	ct := strings.TrimSpace(container)
	if ct == "" {
		return "", fmt.Errorf("container is required")
	}
	trimmedTag := strings.TrimSpace(tag)
	if trimmedTag == "" {
		return "", fmt.Errorf("tag is required")
	}
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s/%s", host, common.RoutingRules, url.PathEscape(trimmedTag))
	body := map[string]interface{}{
		"container": ct,
	}
	if trimmedTarget := strings.TrimSpace(target); trimmedTarget != "" {
		body["target"] = trimmedTarget
	}
	err := DoDeleteRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// RefreshRoutingRules calls POST /api/routing/rules/refresh to manually refresh remote rule lists.
func RefreshRoutingRules(host, token, target, container, tag string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}

	reqUrl := fmt.Sprintf("%s/%s", host, common.RefreshRoutingRules)
	body := map[string]interface{}{}
	if trimmedTarget := strings.TrimSpace(target); trimmedTarget != "" {
		body["target"] = trimmedTarget
	}
	if ct := strings.TrimSpace(container); ct != "" {
		body["container"] = ct
	}
	if trimmedTag := strings.TrimSpace(tag); trimmedTag != "" {
		body["tag"] = trimmedTag
	}
	err := DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// RotateInboundPort resets the forward port for a specific container+inbound (JWT auth via AuthMiddleware).
// target is optional: empty = local node; non-empty = target node name.
// username is optional: empty = token's own user; non-empty = target user (admin only).
// port=0 means auto-allocate; port>0 requests a specific port.
func RotateInboundPort(host, token, target, username, container, inbound string, port int) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.RotateInboundPort)
	body := map[string]interface{}{
		"container": container,
		"inbound":   inbound,
		"port":      port,
	}
	if target != "" {
		body["target"] = target
	}
	if username != "" {
		body["username"] = username
	}
	err := DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// RotateAllPorts resets all forward ports for the authenticated user using make-before-break (JWT auth).
// target is optional: empty = local node; non-empty = target node name.
// username is optional: empty = token's own user; non-empty = target user (admin only).
func RotateAllPorts(host, token, target, username string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.RotateAllPorts)
	body := map[string]interface{}{}
	if target != "" {
		body["target"] = target
	}
	if username != "" {
		body["username"] = username
	}
	err := DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// SetUserRole sets the frontend login role ("admin" or "normal") for the given user.
// Requires admin auth (X-Token or admin JWT).
func SetUserRole(host, token, target, username, role string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/%s/%s/role", host, common.UserRole, username)
	body := map[string]interface{}{
		"role": role,
	}
	if target != "" {
		body["target"] = target
	}
	err := DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// SetUserBandwidth sets bandwidth limits for a user.
// uploadBps/downloadBps: nil = no change, non-nil = set value (0 = unlimited).
func SetUserBandwidth(host, token, target, username string, uploadBps, downloadBps *int64) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/%s/%s/bandwidth", host, common.UserBandwidth, username)
	body := map[string]interface{}{}
	if target != "" {
		body["target"] = target
	}
	if uploadBps != nil {
		body["upload_bps"] = *uploadBps
	}
	if downloadBps != nil {
		body["download_bps"] = *downloadBps
	}
	err := DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// GetNodeBandwidth calls GET /api/node/:name/bandwidth for a specific node name or node_id.
func GetNodeBandwidth(host, token, name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", fmt.Errorf("node name is required")
	}
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/api/node/%s/bandwidth", host, url.PathEscape(trimmed))
	err := DoGetRequest(reqUrl, token, nil, getCallBackFunc(cb))
	return result, err
}

// SetNodeBandwidth calls PUT /api/node/:name/bandwidth to set node-level aggregate bandwidth limits.
// name accepts a node name, node_id, or "all".
// uploadBps/downloadBps: nil = no change, non-nil = set value (0 = unlimited).
func SetNodeBandwidth(host, token, name string, uploadBps, downloadBps *int64) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", fmt.Errorf("node name is required")
	}
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/api/node/%s/bandwidth", host, url.PathEscape(trimmed))
	body := map[string]interface{}{}
	if uploadBps != nil {
		body["upload_bps"] = *uploadBps
	}
	if downloadBps != nil {
		body["download_bps"] = *downloadBps
	}
	err := DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// SetInboundBandwidth calls PUT /api/inbounds/bandwidth to set per-inbound aggregate bandwidth limits.
// uploadBps/downloadBps: nil = no change, non-nil = set value (0 = unlimited).
func SetInboundBandwidth(host, token, target, container, name string, uploadBps, downloadBps *int64) (string, error) {
	ct := strings.TrimSpace(container)
	if ct == "" {
		return "", fmt.Errorf("container is required")
	}
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return "", fmt.Errorf("name is required")
	}
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/api/inbounds/bandwidth", host)
	body := map[string]interface{}{
		"container": ct,
		"name":      trimmedName,
	}
	if trimmedTarget := strings.TrimSpace(target); trimmedTarget != "" {
		body["target"] = trimmedTarget
	}
	if uploadBps != nil {
		body["upload_bps"] = *uploadBps
	}
	if downloadBps != nil {
		body["download_bps"] = *downloadBps
	}
	err := DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// SetUserClientLimit sets client connection limits for a user.
// maxClients=0 means remove the limit (unlimited).
// recycleDelaySec/drainSec: nil = no change, non-nil = set value.
func SetUserClientLimit(host, token, target, username string, maxClients int, recycleDelaySec, drainSec *int) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/%s/%s/client-limit", host, common.UserClientLimit, username)
	body := map[string]interface{}{
		"max_clients": maxClients,
	}
	if target != "" {
		body["target"] = target
	}
	if recycleDelaySec != nil {
		body["recycle_delay_sec"] = *recycleDelaySec
	}
	if drainSec != nil {
		body["drain_sec"] = *drainSec
	}
	err := DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// Logout revokes the current JWT by calling POST /logout.
// The token must be a Bearer JWT ("Bearer <jwt>"); X-Token is rejected by the server.
func Logout(host, token string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.Logout)
	err := DoPostRequest(reqUrl, token, map[string]interface{}{}, getCallBackFunc(cb))
	return result, err
}

// Profile returns the current user's profile from GET /api/profile.
// The token must be a Bearer JWT; X-Token is rejected by the server.
func Profile(host, token string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.Profile)
	err := DoGetRequest(reqUrl, token, map[string]interface{}{}, getCallBackFunc(cb))
	return result, err
}

// ChangePassword changes the authenticated user's own password via PUT /api/profile/password.
// Requires JWT auth.
func ChangePassword(host, token, oldPassword, newPassword string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.ChangePassword)
	body := map[string]interface{}{
		"old_password": oldPassword,
		"new_password": newPassword,
	}
	err := DoPutRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// TransferCert transfers a certificate to target nodes via POST /api/cert/transfer.
func TransferCert(host, token, target, domain string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.TransferCert)
	body := map[string]interface{}{
		"target": target,
		"domain": domain,
	}
	err := DoPostRequest(reqUrl, token, body, getCallBackFunc(cb))
	return result, err
}

// GetStatus returns node status from GET /api/status.
func GetStatus(host, token, target string) (string, error) {
	result := ""
	cb := func(resp *http.Response) error {
		d, err := readBody(resp)
		if err != nil {
			return err
		}
		result = string(d)
		return nil
	}
	params := map[string]interface{}{}
	if target != "" {
		params["target"] = target
	}
	reqUrl := fmt.Sprintf("%s/%s", host, common.Status)
	err := DoGetRequest(reqUrl, token, params, getCallBackFunc(cb))
	return result, err
}
