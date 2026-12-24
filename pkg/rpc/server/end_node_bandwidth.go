package server

import (
	context "context"
	"fmt"
	"strings"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/forward"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/lureiny/v2raymg/pkg/store"
)

func validateBandwidthSentinels(reqUp, reqDown int64) error {
	if reqUp < -1 {
		return fmt.Errorf("invalid upload_bps %d: must be >= -1 (0=keep, -1=remove, >0=set)", reqUp)
	}
	if reqDown < -1 {
		return fmt.Errorf("invalid download_bps %d: must be >= -1 (0=keep, -1=remove, >0=set)", reqDown)
	}
	return nil
}

// resolveMergedBandwidth merges sentinel request values against current limits.
// Sentinel rules: < -1 -> error; 0 -> keep cur; -1 -> 0 (remove); > 0 -> req value.
func resolveMergedBandwidth(curUp, curDown, reqUp, reqDown int64) (newUp, newDown int64, err error) {
	if err := validateBandwidthSentinels(reqUp, reqDown); err != nil {
		return 0, 0, err
	}
	newUp = curUp
	switch {
	case reqUp == -1:
		newUp = 0
	case reqUp > 0:
		newUp = reqUp
	}
	newDown = curDown
	switch {
	case reqDown == -1:
		newDown = 0
	case reqDown > 0:
		newDown = reqDown
	}
	return newUp, newDown, nil
}

func (s *EndNodeServer) readNodeBandwidth() (up, down int64, err error) {
	if s == nil {
		return 0, 0, nil
	}
	if s.bandwidthCtrl != nil {
		if v, ok := s.bandwidthCtrl.GetNodeBandwidthLimit(forward.BandwidthUpload); ok && v > 0 {
			up = v
		}
		if v, ok := s.bandwidthCtrl.GetNodeBandwidthLimit(forward.BandwidthDownload); ok && v > 0 {
			down = v
		}
		return up, down, nil
	}
	if s.bandwidthStore != nil {
		rec, err := s.bandwidthStore.Get(store.BandwidthScopeNode, "")
		if err != nil {
			return 0, 0, err
		}
		if rec != nil {
			return rec.UploadBps, rec.DownloadBps, nil
		}
	}
	return 0, 0, nil
}

func (s *EndNodeServer) currentNodeBandwidth() (up, down int64) {
	up, down, err := s.readNodeBandwidth()
	if err != nil {
		log.Warn("read node bandwidth limit from store failed", "err", err)
		return 0, 0
	}
	return up, down
}

func (s *EndNodeServer) readInboundBandwidth(ct contracts.ContainerType, tag string) (up, down int64, err error) {
	if s == nil {
		return 0, 0, nil
	}
	normCT := contracts.NormalizeContainerType(string(ct))
	tag = strings.TrimSpace(tag)
	if normCT == "" || tag == "" {
		return 0, 0, nil
	}
	if s.bandwidthCtrl != nil {
		if v, ok := s.bandwidthCtrl.GetInboundBandwidthLimit(normCT, tag, forward.BandwidthUpload); ok && v > 0 {
			up = v
		}
		if v, ok := s.bandwidthCtrl.GetInboundBandwidthLimit(normCT, tag, forward.BandwidthDownload); ok && v > 0 {
			down = v
		}
		return up, down, nil
	}
	if s.bandwidthStore != nil {
		key := forward.InboundBandwidthKey(normCT, tag)
		rec, err := s.bandwidthStore.Get(store.BandwidthScopeInbound, key)
		if err != nil {
			return 0, 0, err
		}
		if rec != nil {
			return rec.UploadBps, rec.DownloadBps, nil
		}
	}
	return 0, 0, nil
}

func (s *EndNodeServer) currentInboundBandwidth(ct contracts.ContainerType, tag string) (up, down int64) {
	up, down, err := s.readInboundBandwidth(ct, tag)
	if err != nil {
		log.Warn("read inbound bandwidth limit from store failed",
			"container", string(contracts.NormalizeContainerType(string(ct))),
			"name", strings.TrimSpace(tag),
			"err", err,
		)
		return 0, 0
	}
	return up, down
}

func (s *EndNodeServer) enrichInboundBandwidth(ct contracts.ContainerType, tag string) (up, down int64) {
	return s.currentInboundBandwidth(ct, tag)
}

func (s *EndNodeServer) applyBandwidthToController(scope, targetKey string, ct contracts.ContainerType, tag string, up, down int64) error {
	if s == nil || s.bandwidthCtrl == nil {
		return nil
	}
	switch scope {
	case store.BandwidthScopeNode:
		prevUp, _ := s.bandwidthCtrl.GetNodeBandwidthLimit(forward.BandwidthUpload)
		if err := s.bandwidthCtrl.SetNodeBandwidthLimit(forward.BandwidthUpload, up); err != nil {
			return err
		}
		if err := s.bandwidthCtrl.SetNodeBandwidthLimit(forward.BandwidthDownload, down); err != nil {
			if rbErr := s.bandwidthCtrl.SetNodeBandwidthLimit(forward.BandwidthUpload, prevUp); rbErr != nil {
				log.Error("rollback node upload bandwidth limit failed", "prev_upload_bps", prevUp, "err", rbErr)
			}
			return err
		}
		return nil
	case store.BandwidthScopeInbound:
		normCT := contracts.NormalizeContainerType(string(ct))
		tag = strings.TrimSpace(tag)
		if normCT == "" || tag == "" {
			rawCT, rawTag, ok := strings.Cut(targetKey, ":")
			if ok {
				normCT = contracts.NormalizeContainerType(rawCT)
				tag = strings.TrimSpace(rawTag)
			}
		}
		if forward.InboundBandwidthKey(normCT, tag) == "" {
			return fmt.Errorf("invalid inbound bandwidth target (%q, %q)", ct, tag)
		}
		prevUp, _ := s.bandwidthCtrl.GetInboundBandwidthLimit(normCT, tag, forward.BandwidthUpload)
		if err := s.bandwidthCtrl.SetInboundBandwidthLimit(normCT, tag, forward.BandwidthUpload, up); err != nil {
			return err
		}
		if err := s.bandwidthCtrl.SetInboundBandwidthLimit(normCT, tag, forward.BandwidthDownload, down); err != nil {
			if rbErr := s.bandwidthCtrl.SetInboundBandwidthLimit(normCT, tag, forward.BandwidthUpload, prevUp); rbErr != nil {
				log.Error("rollback inbound upload bandwidth limit failed",
					"container", string(normCT), "name", tag, "prev_upload_bps", prevUp, "err", rbErr)
			}
			return err
		}
		return nil
	default:
		return fmt.Errorf("invalid bandwidth scope %q", scope)
	}
}

// GetNodeBandwidth returns the effective node-wide upload and download bandwidth limits (0 = unlimited).
func (s *EndNodeServer) GetNodeBandwidth(ctx context.Context, req *proto.GetNodeBandwidthReq) (*proto.GetNodeBandwidthRsp, error) {
	rsp := &proto.GetNodeBandwidthRsp{Code: 0}
	rsp.UploadBps, rsp.DownloadBps = s.currentNodeBandwidth()
	return rsp, nil
}

func (s *EndNodeServer) restoreBandwidthStoreRecord(scope, targetKey string, prev *store.BandwidthLimitRecord) {
	if s == nil || s.bandwidthStore == nil {
		return
	}
	if prev == nil {
		if err := s.bandwidthStore.Delete(scope, targetKey); err != nil {
			log.Warn("rollback bandwidth limit in store (delete) failed",
				"scope", scope, "target_key", targetKey, "err", err)
		}
		return
	}
	if err := s.bandwidthStore.Upsert(prev); err != nil {
		log.Warn("rollback bandwidth limit in store (restore) failed",
			"scope", scope, "target_key", targetKey,
			"upload_bps", prev.UploadBps, "download_bps", prev.DownloadBps, "err", err)
	}
}

// SetNodeBandwidth updates node-wide upload and/or download bandwidth limits.
// Sentinel values: 0 = keep current, -1 = remove limit, > 0 = set limit.
// Persists to SQLite before mutating the runtime controller (fail-closed) and
// restores the previous store record if applying to the controller fails.
func (s *EndNodeServer) SetNodeBandwidth(ctx context.Context, req *proto.SetNodeBandwidthReq) (*proto.SetNodeBandwidthRsp, error) {
	rsp := &proto.SetNodeBandwidthRsp{Code: 0}
	if err := validateBandwidthSentinels(req.GetUploadBps(), req.GetDownloadBps()); err != nil {
		rsp.Code = 601
		rsp.Msg = err.Error()
		return rsp, nil
	}
	if s == nil || (s.bandwidthCtrl == nil && s.bandwidthStore == nil) {
		rsp.Code = 600
		rsp.Msg = "bandwidth controller and store not initialized"
		return rsp, nil
	}

	s.bandwidthOpMu.Lock()
	defer s.bandwidthOpMu.Unlock()

	curUp, curDown, err := s.readNodeBandwidth()
	if err != nil {
		log.Error("SetNodeBandwidth read current limit failed", "err", err)
		rsp.Code = 600
		rsp.Msg = fmt.Sprintf("read node bandwidth limit failed: %v", err)
		return rsp, nil
	}

	newUp, newDown, err := resolveMergedBandwidth(curUp, curDown, req.GetUploadBps(), req.GetDownloadBps())
	if err != nil {
		rsp.Code = 601
		rsp.Msg = err.Error()
		return rsp, nil
	}

	var prevRec *store.BandwidthLimitRecord
	if s.bandwidthStore != nil {
		prevRec, err = s.bandwidthStore.Get(store.BandwidthScopeNode, "")
		if err != nil {
			log.Error("SetNodeBandwidth read previous store record failed", "err", err)
			rsp.Code = 600
			rsp.Msg = fmt.Sprintf("read node bandwidth limit failed: %v", err)
			return rsp, nil
		}
		if err := s.bandwidthStore.Upsert(&store.BandwidthLimitRecord{
			Scope:       store.BandwidthScopeNode,
			TargetKey:   "",
			UploadBps:   newUp,
			DownloadBps: newDown,
		}); err != nil {
			log.Error("SetNodeBandwidth persist failed", "upload_bps", newUp, "download_bps", newDown, "err", err)
			rsp.Code = 600
			rsp.Msg = fmt.Sprintf("persist node bandwidth limit failed: %v", err)
			return rsp, nil
		}
	}

	if err := s.applyBandwidthToController(store.BandwidthScopeNode, "", "", "", newUp, newDown); err != nil {
		log.Error("SetNodeBandwidth apply to controller failed after store write; rolling back store",
			"upload_bps", newUp, "download_bps", newDown, "err", err)
		s.restoreBandwidthStoreRecord(store.BandwidthScopeNode, "", prevRec)
		rsp.Code = 600
		rsp.Msg = fmt.Sprintf("apply node bandwidth limit failed: %v", err)
		return rsp, nil
	}

	rsp.UploadBps = newUp
	rsp.DownloadBps = newDown
	return rsp, nil
}

// SetInboundBandwidth updates upload and/or download bandwidth limits for an existing inbound.
// Sentinel values: 0 = keep current, -1 = remove limit, > 0 = set limit.
// Lock order: inboundOpMu -> WithContainer(ct) -> bandwidthOpMu.
// Persists to SQLite before mutating the runtime controller (fail-closed).
func (s *EndNodeServer) SetInboundBandwidth(ctx context.Context, req *proto.SetInboundBandwidthReq) (*proto.SetInboundBandwidthRsp, error) {
	rsp := &proto.SetInboundBandwidthRsp{Code: 0}

	ct := contracts.NormalizeContainerType(req.GetContainer())
	if ct == "" {
		rsp.Code = 601
		rsp.Msg = "container is required"
		return rsp, nil
	}
	name := strings.TrimSpace(req.GetName())
	if name == "" {
		rsp.Code = 601
		rsp.Msg = "name is required"
		return rsp, nil
	}
	if err := validateBandwidthSentinels(req.GetUploadBps(), req.GetDownloadBps()); err != nil {
		rsp.Code = 601
		rsp.Msg = err.Error()
		return rsp, nil
	}
	if s == nil || s.containerMgr == nil {
		rsp.Code = 600
		rsp.Msg = "container manager not initialized"
		return rsp, nil
	}
	if s.bandwidthCtrl == nil && s.bandwidthStore == nil {
		rsp.Code = 600
		rsp.Msg = "bandwidth controller and store not initialized"
		return rsp, nil
	}

	s.inboundOpMu.Lock()
	defer s.inboundOpMu.Unlock()

	var (
		errCode int32
		errMsg  string
		outUp   int64
		outDown int64
	)
	err := s.containerMgr.WithContainer(ct, func(c container.Container) error {
		inb, inbErr := c.GetInboundConfig(name)
		exists := inbErr == nil && inb != nil
		if !exists {
			if mp, ok := c.(container.InboundMetaProvider); ok {
				_, exists = mp.GetInboundMeta(name)
			}
		}
		if !exists {
			errCode = 601
			errMsg = fmt.Sprintf("inbound %s:%s not found", ct, name)
			return fmt.Errorf("%s", errMsg)
		}

		s.bandwidthOpMu.Lock()
		defer s.bandwidthOpMu.Unlock()

		curUp, curDown, readErr := s.readInboundBandwidth(ct, name)
		if readErr != nil {
			log.Error("SetInboundBandwidth read current limit failed",
				"container", string(ct), "name", name, "err", readErr)
			errCode = 600
			errMsg = fmt.Sprintf("read inbound bandwidth limit failed: %v", readErr)
			return readErr
		}

		newUp, newDown, mergeErr := resolveMergedBandwidth(curUp, curDown, req.GetUploadBps(), req.GetDownloadBps())
		if mergeErr != nil {
			errCode = 601
			errMsg = mergeErr.Error()
			return mergeErr
		}

		key := forward.InboundBandwidthKey(ct, name)
		var prevRec *store.BandwidthLimitRecord
		if s.bandwidthStore != nil {
			var prevErr error
			prevRec, prevErr = s.bandwidthStore.Get(store.BandwidthScopeInbound, key)
			if prevErr != nil {
				log.Error("SetInboundBandwidth read previous store record failed",
					"container", string(ct), "name", name, "err", prevErr)
				errCode = 600
				errMsg = fmt.Sprintf("read inbound bandwidth limit failed: %v", prevErr)
				return prevErr
			}
			if upsertErr := s.bandwidthStore.Upsert(&store.BandwidthLimitRecord{
				Scope:       store.BandwidthScopeInbound,
				TargetKey:   key,
				UploadBps:   newUp,
				DownloadBps: newDown,
			}); upsertErr != nil {
				log.Error("SetInboundBandwidth persist failed",
					"container", string(ct), "name", name,
					"upload_bps", newUp, "download_bps", newDown, "err", upsertErr)
				errCode = 600
				errMsg = fmt.Sprintf("persist inbound bandwidth limit failed: %v", upsertErr)
				return upsertErr
			}
		}

		if applyErr := s.applyBandwidthToController(store.BandwidthScopeInbound, key, ct, name, newUp, newDown); applyErr != nil {
			log.Error("SetInboundBandwidth apply to controller failed after store write; rolling back store",
				"container", string(ct), "name", name,
				"upload_bps", newUp, "download_bps", newDown, "err", applyErr)
			s.restoreBandwidthStoreRecord(store.BandwidthScopeInbound, key, prevRec)
			errCode = 600
			errMsg = fmt.Sprintf("apply inbound bandwidth limit failed: %v", applyErr)
			return applyErr
		}

		outUp = newUp
		outDown = newDown
		return nil
	})
	if err != nil {
		if errCode != 0 {
			rsp.Code = errCode
			rsp.Msg = errMsg
		} else {
			rsp.Code = 601
			rsp.Msg = fmt.Sprintf("container %q (resolved from %q) not found or not enabled", ct, req.GetContainer())
		}
		return rsp, nil
	}

	rsp.UploadBps = outUp
	rsp.DownloadBps = outDown
	return rsp, nil
}

// persistAndApplyInboundBandwidth persists and applies initial bandwidth limits
// for a newly created inbound. Callers holding inboundOpMu/WithContainer(ct)
// preserve lock ordering: inboundOpMu -> WithContainer(ct) -> bandwidthOpMu.
// On store error, neither store nor controller is mutated. On controller apply
// error, the newly written store row and controller state are rolled back.
func (s *EndNodeServer) persistAndApplyInboundBandwidth(ct contracts.ContainerType, tag string, up, down int64) error {
	if up < 0 || down < 0 {
		return fmt.Errorf("upload_bps and download_bps must be >= 0")
	}
	if up == 0 && down == 0 {
		return nil
	}
	normCT := contracts.NormalizeContainerType(string(ct))
	tag = strings.TrimSpace(tag)
	key := forward.InboundBandwidthKey(normCT, tag)
	if key == "" {
		return fmt.Errorf("invalid inbound bandwidth target (%q, %q)", ct, tag)
	}
	if s == nil || (s.bandwidthStore == nil && s.bandwidthCtrl == nil) {
		return fmt.Errorf("bandwidth controller and store not initialized")
	}

	s.bandwidthOpMu.Lock()
	defer s.bandwidthOpMu.Unlock()

	var (
		prevUp, prevDown       int64
		hadPrevUp, hadPrevDown bool
	)
	if s.bandwidthCtrl != nil {
		prevUp, hadPrevUp = s.bandwidthCtrl.GetInboundBandwidthLimit(normCT, tag, forward.BandwidthUpload)
		prevDown, hadPrevDown = s.bandwidthCtrl.GetInboundBandwidthLimit(normCT, tag, forward.BandwidthDownload)
	}

	if s.bandwidthStore != nil {
		if err := s.bandwidthStore.Upsert(&store.BandwidthLimitRecord{
			Scope:       store.BandwidthScopeInbound,
			TargetKey:   key,
			UploadBps:   up,
			DownloadBps: down,
		}); err != nil {
			return fmt.Errorf("persist inbound bandwidth limit: %w", err)
		}
	}

	if err := s.applyBandwidthToController(store.BandwidthScopeInbound, key, normCT, tag, up, down); err != nil {
		log.Error("apply inbound bandwidth limit failed after store write; rolling back",
			"container", string(normCT), "name", tag, "upload_bps", up, "download_bps", down, "err", err)
		if s.bandwidthStore != nil {
			if delErr := s.bandwidthStore.Delete(store.BandwidthScopeInbound, key); delErr != nil {
				log.Warn("rollback inbound bandwidth limit in store failed",
					"container", string(normCT), "name", tag, "err", delErr)
			}
		}
		if s.bandwidthCtrl != nil {
			if !hadPrevUp && !hadPrevDown {
				s.bandwidthCtrl.DropInboundBandwidth(normCT, tag)
			} else {
				_ = s.bandwidthCtrl.SetInboundBandwidthLimit(normCT, tag, forward.BandwidthUpload, prevUp)
				_ = s.bandwidthCtrl.SetInboundBandwidthLimit(normCT, tag, forward.BandwidthDownload, prevDown)
			}
		}
		return fmt.Errorf("apply inbound bandwidth limit: %w", err)
	}
	return nil
}

// cleanupInboundBandwidth removes persisted and in-memory bandwidth limits for
// a deleted inbound on a best-effort basis.
func (s *EndNodeServer) cleanupInboundBandwidth(ct contracts.ContainerType, tag string) {
	if s == nil {
		return
	}
	normCT := contracts.NormalizeContainerType(string(ct))
	tag = strings.TrimSpace(tag)
	key := forward.InboundBandwidthKey(normCT, tag)
	if key == "" {
		return
	}

	s.bandwidthOpMu.Lock()
	defer s.bandwidthOpMu.Unlock()

	if s.bandwidthStore != nil {
		if err := s.bandwidthStore.Delete(store.BandwidthScopeInbound, key); err != nil {
			log.Warn("delete inbound bandwidth limit from store failed",
				"container", string(normCT), "name", tag, "err", err)
		}
	}
	if s.bandwidthCtrl != nil {
		s.bandwidthCtrl.DropInboundBandwidth(normCT, tag)
	}
}
