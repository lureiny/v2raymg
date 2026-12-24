package server

import (
	context "context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"

	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/appconfig"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/proxy/core/container"
	"github.com/lureiny/v2raymg/pkg/proxy/core/contracts"
	"github.com/lureiny/v2raymg/pkg/proxy/core/inbound"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params"
	"github.com/lureiny/v2raymg/pkg/proxy/core/params/protocolparams"
	"github.com/lureiny/v2raymg/pkg/rpc/client"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"github.com/lureiny/v2raymg/pkg/store"
)

// getXrayContainer gets the xray Container.
func (s *EndNodeServer) getXrayContainer() (container.Container, error) {
	c, ok := s.containerMgr.Get(contracts.ContainerXray)
	if !ok {
		return nil, fmt.Errorf("xray container not found")
	}
	return c, nil
}

// getContainerByType looks up a registered container by type string.
// Empty string defaults to xray for backward compatibility with older callers
// that omit container_type. Container names are normalized via
// contracts.NormalizeContainerType (including "hysteria2" -> "hysteria").
// Any other value is passed through to the ContainerMgr; unknown or unregistered
// types surface as "container not found or not enabled".
func (s *EndNodeServer) getContainerByType(containerType string) (container.Container, error) {
	ct := contracts.NormalizeContainerType(containerType)
	if ct == "" {
		ct = contracts.ContainerXray
	}
	if s == nil || s.containerMgr == nil {
		return nil, fmt.Errorf("container %q (resolved from %q) not found or not enabled", ct, containerType)
	}
	c, ok := s.containerMgr.Get(ct)
	if !ok {
		// Use the resolved ct in the message so empty/"hysteria2" input
		// shows the actual lookup that failed, not just the raw caller string.
		return nil, fmt.Errorf("container %q (resolved from %q) not found or not enabled", ct, containerType)
	}
	return c, nil
}

func (s *EndNodeServer) AddInbound(ctx context.Context, inboundOpReq *proto.InboundOpReq) (*proto.InboundOpRsp, error) {
	inboundOpRsp := &proto.InboundOpRsp{Code: 0}
	if s == nil || s.containerMgr == nil {
		errMsg := "get xray runtime api err > container manager not initialized"
		log.Error("add inbound failed", "err", errMsg)
		inboundOpRsp.Code = 600
		inboundOpRsp.Msg = errMsg
		return inboundOpRsp, nil
	}
	// InboundInfo is base64-encoded xray native JSON (compatible with old proxy/manager/Inbound.Init)
	inboundJSON, decErr := base64.StdEncoding.DecodeString(inboundOpReq.GetInboundInfo())
	if decErr != nil {
		// fallback: treat as raw JSON if not base64
		inboundJSON = []byte(inboundOpReq.GetInboundInfo())
	}
	var nativeHeader struct {
		Tag string `json:"tag"`
	}
	if err := json.Unmarshal(inboundJSON, &nativeHeader); err == nil && nativeHeader.Tag != "" {
		if err := contracts.ValidateInboundTag(nativeHeader.Tag); err != nil {
			errMsg := fmt.Sprintf("invalid inbound tag %q: %v", nativeHeader.Tag, err)
			log.Error("add inbound failed", "err", errMsg)
			inboundOpRsp.Msg = errMsg
			inboundOpRsp.Code = 601
			return inboundOpRsp, nil
		}
	}

	s.inboundOpMu.Lock()
	defer s.inboundOpMu.Unlock()

	var (
		errCode int32
		errMsg  string
	)
	err := s.containerMgr.WithContainer(contracts.ContainerXray, func(c container.Container) error {
		rapi, ok := c.(container.RuntimeAPI)
		if !ok {
			errCode = 600
			errMsg = "get xray runtime api err > xray container does not implement RuntimeAPI"
			return fmt.Errorf("%s", errMsg)
		}
		if nativeHeader.Tag != "" {
			if existingCT, exists := s.inboundTagExistsAnywhere(nativeHeader.Tag); exists {
				errCode = 601
				errMsg = fmt.Sprintf("inbound tag %q already exists in container %s", nativeHeader.Tag, existingCT)
				return fmt.Errorf("%s", errMsg)
			}
		}
		if addErr := rapi.AddInboundNative(inboundJSON); addErr != nil {
			errCode = 601
			errMsg = fmt.Sprintf("add inbound err > %v", addErr)
			return addErr
		}
		return nil
	})
	if err != nil {
		if errCode == 0 {
			errCode = 600
			errMsg = fmt.Sprintf("get xray runtime api err > %v", err)
		}
		log.Error("add inbound failed", "err", errMsg, "inbound_info", inboundOpReq.GetInboundInfo())
		inboundOpRsp.Code = errCode
		inboundOpRsp.Msg = errMsg
		return inboundOpRsp, nil
	}
	return inboundOpRsp, nil
}

func (s *EndNodeServer) GetInbound(ctx context.Context, getInboundReq *proto.GetInboundReq) (*proto.GetInboundRsp, error) {
	getInboundRsp := &proto.GetInboundRsp{Code: 0}
	if s == nil || s.containerMgr == nil {
		errMsg := "container manager not initialized"
		log.Error("get inbound failed", "err", errMsg, "tag", getInboundReq.GetTag())
		getInboundRsp.Code = 901
		getInboundRsp.Msg = errMsg
		return getInboundRsp, nil
	}

	tag := strings.TrimSpace(getInboundReq.GetTag())
	if tag != "" {
		detail, err := s.containerMgr.GetInboundDetail(tag, "", chain.SummarizeURI)
		if err != nil {
			log.Error("get inbound failed", "err", err.Error(), "tag", tag)
			getInboundRsp.Code = 901
			getInboundRsp.Msg = err.Error()
			return getInboundRsp, nil
		}
		if detail != nil {
			detail.UploadBps, detail.DownloadBps = s.enrichInboundBandwidth(detail.Container, detail.Tag)
		}
		data, err := json.Marshal(detail)
		if err != nil {
			log.Error("encode inbound failed", "err", err.Error(), "tag", tag)
			getInboundRsp.Code = 902
			getInboundRsp.Msg = err.Error()
			return getInboundRsp, nil
		}
		getInboundRsp.Data = string(data)
		return getInboundRsp, nil
	}

	details, err := s.containerMgr.ListInboundDetails("", chain.SummarizeURI)
	if err != nil {
		log.Error("list inbound details failed", "err", err.Error())
		getInboundRsp.Code = 902
		getInboundRsp.Msg = err.Error()
		return getInboundRsp, nil
	}
	if details == nil {
		details = []*inbound.Detail{}
	}
	for _, detail := range details {
		if detail != nil {
			detail.UploadBps, detail.DownloadBps = s.enrichInboundBandwidth(detail.Container, detail.Tag)
		}
	}
	data, err := json.Marshal(details)
	if err != nil {
		log.Error("encode inbound list failed", "err", err.Error())
		getInboundRsp.Code = 902
		getInboundRsp.Msg = err.Error()
		return getInboundRsp, nil
	}
	getInboundRsp.Data = string(data)
	return getInboundRsp, nil
}

func (s *EndNodeServer) UpdateProxy(ctx context.Context, updateProxyReq *proto.UpdateProxyReq) (*proto.UpdateProxyRsp, error) {
	updateProxyRsp := &proto.UpdateProxyRsp{Code: 0}
	tag := updateProxyReq.GetTag()
	c, err := s.getXrayContainer()
	if err != nil {
		log.Error("update proxy failed", "err", err.Error())
		updateProxyRsp.Code = 1002
		updateProxyRsp.Msg = err.Error()
		return updateProxyRsp, nil
	}
	currentVersion := c.Version()
	if tag == currentVersion || "v"+tag == currentVersion {
		updateProxyRsp.Msg = "current version is same with dst version"
		return updateProxyRsp, nil
	}
	result, err := c.Update(ctx, container.UpdateRequest{TargetTag: tag})
	if err != nil {
		log.Error("update proxy failed", "err", err.Error(), "tag", tag)
		updateProxyRsp.Code = 1002
		updateProxyRsp.Msg = err.Error()
		return updateProxyRsp, nil
	}
	if result != nil {
		log.Info("proxy updated", "to_version", result.ToVersion)
	}
	return updateProxyRsp, nil
}

func (s *EndNodeServer) FastAddInbound(ctx context.Context, fastAddInboundReq *proto.FastAddInboundReq) (*proto.FastAddInboundRsp, error) {
	fastAddInboundRsp := &proto.FastAddInboundRsp{Code: 0}

	rawContainerType := fastAddInboundReq.GetContainerType()
	ct := contracts.NormalizeContainerType(rawContainerType)
	if ct == "" {
		ct = contracts.ContainerXray
	}
	if s == nil || s.containerMgr == nil {
		fastAddInboundRsp.Code = 1020
		fastAddInboundRsp.Msg = fmt.Sprintf("container %q (resolved from %q) not found or not enabled", ct, rawContainerType)
		return fastAddInboundRsp, nil
	}
	reqUploadBps := fastAddInboundReq.GetUploadBps()
	reqDownloadBps := fastAddInboundReq.GetDownloadBps()
	if reqUploadBps < 0 || reqDownloadBps < 0 {
		fastAddInboundRsp.Code = 601
		fastAddInboundRsp.Msg = "upload_bps and download_bps must be >= 0"
		return fastAddInboundRsp, nil
	}
	if (reqUploadBps > 0 || reqDownloadBps > 0) && s.bandwidthCtrl == nil && s.bandwidthStore == nil {
		fastAddInboundRsp.Code = 600
		fastAddInboundRsp.Msg = "bandwidth controller and store not initialized"
		return fastAddInboundRsp, nil
	}

	var (
		protocol         string
		transport        string
		security         string
		inboundType      contracts.InboundType
		chainURI         string
		outboundTag      string
		boundOutboundURI string
		chainRef         *contracts.ChainRef
		inboundGroups    []string
		remark           string
		tag              string
		preErrCode       int32
		preErrMsg        string
	)
	preErr := s.containerMgr.WithContainer(ct, func(c container.Container) error {
		switch fastAddInboundReq.GetInboundBuilderType() {
		case proto.BuilderType_VLESSSettingBuilderType:
			protocol = "vless"
		case proto.BuilderType_VMESSSettingBuilderType:
			protocol = "vmess"
		case proto.BuilderType_TrojanSettingBuilderType:
			protocol = "trojan"
		case proto.BuilderType_SSSettingBuilderType:
			protocol = "shadowsocks"
		case proto.BuilderType_Hysteria2SettingBuilderType:
			protocol = "hysteria2"
		case proto.BuilderType_TUICSettingBuilderType:
			protocol = "tuic"
		case proto.BuilderType_AnyTLSSettingBuilderType:
			protocol = "anytls"
		default:
			preErrCode = 1020
			preErrMsg = "unsupport protocol"
			return fmt.Errorf("%s", preErrMsg)
		}

		// Resolve transport: prefer new string field, fall back to legacy enum.
		// QUIC-native (hysteria2, tuic) and TCP-native (anytls) have no pluggable
		// transport — leave transport empty so downstream protocolparams can
		// validate correctly instead of rejecting "tcp" as an invalid combination.
		transport = fastAddInboundReq.GetTransport()
		if transport == "" {
			switch protocol {
			case "hysteria2", "tuic", "anytls":
				// protocol-native; no transport layer
			default:
				switch fastAddInboundReq.GetStreamBuilderType() {
				case proto.BuilderType_TCPBuilderType:
					transport = "tcp"
				case proto.BuilderType_WSBuilderType:
					transport = "ws"
				case proto.BuilderType_GrpcBuilderType:
					transport = "grpc"
				case proto.BuilderType_HttpBuilderType:
					transport = "h2"
				default:
					transport = "tcp"
				}
			}
		}

		security = resolveFastAddSecurity(protocol, fastAddInboundReq.GetSecurity(), fastAddInboundReq.GetIsXtls())

		rawType := strings.TrimSpace(fastAddInboundReq.GetInboundType())
		chainURI = strings.TrimSpace(fastAddInboundReq.GetChainUri())
		outboundTag = strings.TrimSpace(fastAddInboundReq.GetOutboundTag())
		chainRef = protoChainRefToContracts(fastAddInboundReq.GetChainRef())
		if chainURI != "" && outboundTag != "" {
			preErrCode = 1020
			preErrMsg = "chain_uri and outbound_tag are mutually exclusive"
			return fmt.Errorf("%s", preErrMsg)
		}
		if outboundTag != "" && chainRef != nil && !chainRef.IsEmpty() {
			preErrCode = 1020
			preErrMsg = "outbound_tag and chain_ref are mutually exclusive"
			return fmt.Errorf("%s", preErrMsg)
		}
		var err error
		if rawType == "" && (chainURI != "" || outboundTag != "") {
			inboundType = contracts.InboundTypeChain
		} else {
			inboundType, err = contracts.NormalizeInboundType(rawType)
			if err != nil {
				preErrCode = 1020
				preErrMsg = err.Error()
				return err
			}
		}
		if inboundType == contracts.InboundTypeChain && chainURI == "" && outboundTag == "" {
			preErrCode = 1020
			preErrMsg = "chain inbound requires chain_uri or outbound_tag"
			return fmt.Errorf("%s", preErrMsg)
		}
		if inboundType == contracts.InboundTypeDirect && chainURI != "" {
			preErrCode = 1020
			preErrMsg = "direct inbound must not specify chain_uri"
			return fmt.Errorf("%s", preErrMsg)
		}
		if inboundType == contracts.InboundTypeDirect && outboundTag != "" {
			preErrCode = 1020
			preErrMsg = "direct inbound must not specify outbound_tag"
			return fmt.Errorf("%s", preErrMsg)
		}
		if inboundType == contracts.InboundTypeDirect && chainRef != nil && !chainRef.IsEmpty() {
			preErrCode = 1020
			preErrMsg = "direct inbound must not specify chain_ref"
			return fmt.Errorf("%s", preErrMsg)
		}

		inboundGroups, err = contracts.NormalizeGroups(fastAddInboundReq.GetGroups())
		if err != nil {
			preErrCode = 1020
			preErrMsg = fmt.Sprintf("invalid groups: %v", err)
			return err
		}
		remark = strings.TrimSpace(fastAddInboundReq.GetRemark())

		tag = strings.TrimSpace(fastAddInboundReq.GetTag())
		if tag == "" {
			tag, err = generateInboundTag(protocol, inboundType)
			if err != nil {
				preErrCode = 1020
				preErrMsg = fmt.Sprintf("generate inbound tag failed: %v", err)
				return err
			}
		}
		if err := contracts.ValidateInboundTag(tag); err != nil {
			preErrCode = 1020
			preErrMsg = fmt.Sprintf("invalid tag %q: %v", tag, err)
			return err
		}
		if existingCT, exists, checkErr := s.inboundTagConflictsForFastAdd(tag, c.Type(), inboundType); checkErr != nil {
			preErrCode = 1020
			preErrMsg = fmt.Sprintf("check inbound tag %q failed: %v", tag, checkErr)
			return checkErr
		} else if exists {
			preErrCode = 1020
			preErrMsg = fmt.Sprintf("inbound tag %q already exists in container %s", tag, existingCT)
			return fmt.Errorf("%s", preErrMsg)
		}

		if inboundType == contracts.InboundTypeChain {
			for _, listenKey := range []string{"listen", "listen_addr"} {
				if extraListen, ok := fastAddInboundReq.GetExtraParams()[listenKey]; ok {
					trimmedListen := strings.TrimSpace(extraListen)
					if trimmedListen != "" && trimmedListen != "127.0.0.1" {
						preErrCode = 1020
						preErrMsg = fmt.Sprintf("chain inbound %s must be 127.0.0.1, got %q", listenKey, extraListen)
						return fmt.Errorf("%s", preErrMsg)
					}
				}
			}
			if outboundTag != "" {
				if err := contracts.ValidateOutboundTag(outboundTag); err != nil {
					preErrCode = 1020
					preErrMsg = fmt.Sprintf("invalid outbound_tag: %v", err)
					return err
				}
				om, ok := c.(container.OutboundManager)
				if !ok {
					preErrCode = 1020
					preErrMsg = fmt.Sprintf("container %s does not support outbound_tag", c.Type())
					return fmt.Errorf("%s", preErrMsg)
				}
				if cc, ok := c.(container.ChainCapable); ok && !cc.SupportsChainOutbound() {
					preErrCode = 1020
					preErrMsg = fmt.Sprintf("container %s does not support chain outbound", c.Type())
					return fmt.Errorf("%s", preErrMsg)
				}
				ob, ok := om.GetOutbound(outboundTag)
				if !ok {
					preErrCode = 1020
					preErrMsg = fmt.Sprintf("outbound %q not found in container %s", outboundTag, c.Type())
					return fmt.Errorf("%s", preErrMsg)
				}
				boundOutboundURI = ob.URI
				if remark == "" {
					remark = strings.TrimSpace(ob.Remark)
				}
				if remark == "" && strings.TrimSpace(ob.URI) != "" {
					if spec, parseErr := chain.ParseURI(ob.URI); parseErr == nil && spec != nil {
						remark = strings.TrimSpace(spec.Remark)
					}
				}
			} else {
				cc, ok := c.(container.ChainCapable)
				if !ok || !cc.SupportsChainOutbound() {
					preErrCode = 1020
					preErrMsg = fmt.Sprintf("container %s does not support chain outbound", c.Type())
					return fmt.Errorf("%s", preErrMsg)
				}
				spec, err := chain.ParseAndValidate(chainURI, s.buildChainAddressPolicy())
				if err != nil {
					preErrCode = 1020
					preErrMsg = fmt.Sprintf("invalid chain_uri (%s): %v", chain.RedactURI(chainURI), err)
					return err
				}
				if err := cc.ValidateChainURI(chainURI); err != nil {
					preErrCode = 1020
					preErrMsg = fmt.Sprintf("container %s rejected chain_uri (%s): %v", c.Type(), chain.RedactURI(chainURI), err)
					return err
				}
				if remark == "" {
					remark = spec.Remark
				}
			}
		}
		return nil
	})
	if preErr != nil {
		if preErrCode != 0 {
			fastAddInboundRsp.Code = preErrCode
			fastAddInboundRsp.Msg = preErrMsg
		} else {
			fastAddInboundRsp.Code = 1020
			fastAddInboundRsp.Msg = fmt.Sprintf("container %q (resolved from %q) not found or not enabled", ct, rawContainerType)
		}
		return fastAddInboundRsp, nil
	}

	// Cert acquisition: only when domain is provided AND security actually needs a cert (tls/xtls),
	// unless caller already supplied self_signed, explicit cert+key file paths, or PEM cert material.
	// Reality, none, and other security types don't use domain certs.
	domain := fastAddInboundReq.GetDomain()
	extraParams := fastAddInboundReq.GetExtraParams()
	if domain != "" && (security == "tls" || security == "xtls") && !shouldSkipFastAddACME(extraParams) {
		if s.certManager == nil {
			fastAddInboundRsp.Code = 1022
			fastAddInboundRsp.Msg = "certManager not initialized"
			return fastAddInboundRsp, nil
		}
		if cert := s.certManager.GetCertInfo(domain); cert == nil {
			if err := s.certManager.ObtainNewCert(domain); err != nil {
				fastAddInboundRsp.Code = 1022
				fastAddInboundRsp.Msg = fmt.Sprintf("obtain new cert of domain[%s] fail > %v", domain, err)
				return fastAddInboundRsp, nil
			}
		}
	}

	reqParams := map[string]any{
		"protocol": protocol,
		"port":     fastAddInboundReq.GetPort(),
		"domain":   domain,
		"security": security,
		"tag":      tag,
	}
	if transport != "" {
		reqParams["transport"] = transport
	}
	// If no domain is provided and security requires TLS, use self-signed cert
	if fastAddInboundReq.GetDomain() == "" && (security == "tls" || security == "xtls") {
		reqParams["self_signed"] = true
	}
	if fastAddInboundReq.GetRealityTarget() != "" {
		reqParams["reality_target"] = fastAddInboundReq.GetRealityTarget()
	}
	if len(fastAddInboundReq.GetRealityServerNames()) > 0 {
		reqParams["reality_server_names"] = fastAddInboundReq.GetRealityServerNames()
	}
	if len(fastAddInboundReq.GetRealityShortIds()) > 0 {
		reqParams["reality_short_ids"] = fastAddInboundReq.GetRealityShortIds()
	}

	// Merge extra_params: pass through all transport/security/sniffing params to Executor.
	// String values are passed as-is; special keys are converted to appropriate types.
	for k, v := range extraParams {
		switch k {
		case "sniffing_enabled", "sniffing_route_only", "tls_reject_unknown_sni", "self_signed", "skip_cert_verify":
			reqParams[k] = isExtraBoolTrue(v)
		case "ocsp_stapling":
			var n int
			fmt.Sscanf(v, "%d", &n)
			reqParams[k] = n
		case "reality_server_names", "sniffing_dest_override", "alpn", "xhttp_host", "http_host":
			reqParams[k] = strings.Split(v, ",")
		case "reality_short_ids":
			if _, exists := reqParams["reality_short_ids"]; !exists {
				reqParams[k] = strings.Split(v, ",")
			}
		default:
			// String params: ws_path, grpc_service_name, httpupgrade_path, httpupgrade_host,
			// xhttp_path, xhttp_mode, tls_min_version, flow, uuid, method, password, etc.
			reqParams[k] = v
		}
	}

	// Enforce validated canonical chain & isolation metadata after extra_params merge.
	reqParams["tag"] = tag
	reqParams["inbound_type"] = string(inboundType)
	reqParams["groups"] = inboundGroups
	reqParams["remark"] = remark
	delete(reqParams, "outbound_tag")
	delete(reqParams, "chain_ref")
	if inboundType == contracts.InboundTypeChain {
		reqParams["listen"] = "127.0.0.1"
		reqParams["listen_addr"] = "127.0.0.1"
		if outboundTag != "" {
			reqParams["outbound_tag"] = outboundTag
			delete(reqParams, "chain_uri")
		} else {
			reqParams["chain_uri"] = chainURI
			if chainRef != nil && !chainRef.IsEmpty() {
				reqParams["chain_ref"] = chainRef
			}
		}
	} else {
		reqParams["chain_uri"] = chainURI
	}

	// Re-check cross-container tag uniqueness, resolve defaults, and execute container
	// FastAddInbound under inboundOpMu + WithContainer so concurrent requests targeting
	// different containers cannot race past tag uniqueness and concurrent DisableContainer
	// cannot stop/close the container mid-mutation.
	s.inboundOpMu.Lock()
	defer s.inboundOpMu.Unlock()

	var (
		addErrCode int32
		addErrMsg  string
	)
	addErr := s.containerMgr.WithContainer(ct, func(c container.Container) error {
		if existingCT, exists, checkErr := s.inboundTagConflictsForFastAdd(tag, c.Type(), inboundType); checkErr != nil {
			addErrCode = 1020
			addErrMsg = fmt.Sprintf("check inbound tag %q failed: %v", tag, checkErr)
			return checkErr
		} else if exists {
			addErrCode = 1020
			addErrMsg = fmt.Sprintf("inbound tag %q already exists in container %s", tag, existingCT)
			return fmt.Errorf("%s", addErrMsg)
		}

		// Container-agnostic normalisation: credential auto-fill + cert-source
		// resolution. Runs AFTER extra_params merge so caller-supplied values
		// always win. scratchDir comes from the container when it has a
		// specific requirement (mihomo: DataDir for SAFE_PATHS compliance),
		// falling back to os.TempDir for containers without one (xray's own
		// resolveFastAddCert already handles /tmp → xray-internal temp files).
		scratchDir := os.TempDir()
		if p, ok := c.(interface{ CertScratchDir() string }); ok {
			scratchDir = p.CertScratchDir()
		}
		// When caller explicitly asks for self_signed while also specifying domain
		// (e.g. for SNI), temporarily hide domain from FillDefaults so it falls
		// through to self-signed generation instead of failing domain cert lookup.
		hideDomainForSelfSigned := (security == "tls" || security == "xtls") &&
			domain != "" &&
			isExtraBoolTrue(extraParams[protocolparams.KeySelfSigned]) &&
			!hasExplicitCertFiles(extraParams) &&
			!hasExplicitPEMCert(extraParams)
		if hideDomainForSelfSigned {
			if strings.TrimSpace(stringMapParam(reqParams, protocolparams.KeyServerName)) == "" &&
				strings.TrimSpace(stringMapParam(reqParams, protocolparams.KeySNI)) == "" {
				reqParams[protocolparams.KeyServerName] = domain
			}
			delete(reqParams, protocolparams.KeyDomain)
		}
		if err := params.FillDefaults(reqParams, protocol, newCertMgrAdapter(s.certManager), scratchDir); err != nil {
			addErrCode = 1020
			addErrMsg = err.Error()
			return err
		}
		if hideDomainForSelfSigned {
			reqParams[protocolparams.KeyDomain] = domain
		}

		if outboundTag != "" {
			if om, ok := c.(container.OutboundManager); ok {
				ob, exists := om.GetOutbound(outboundTag)
				if !exists {
					addErrCode = 1020
					addErrMsg = fmt.Sprintf("outbound %q not found in container %s", outboundTag, c.Type())
					return fmt.Errorf("%s", addErrMsg)
				}
				boundOutboundURI = ob.URI
			}
		}

		var preExistingOutbounds map[string]struct{}
		om, hasOM := c.(container.OutboundManager)
		trackAutoOutbound := inboundType == contracts.InboundTypeChain && outboundTag == "" && (reqUploadBps > 0 || reqDownloadBps > 0) && hasOM
		if trackAutoOutbound {
			existing := om.ListOutbounds()
			preExistingOutbounds = make(map[string]struct{}, len(existing))
			for _, ob := range existing {
				if obTag := strings.TrimSpace(ob.Tag); obTag != "" {
					preExistingOutbounds[obTag] = struct{}{}
				}
			}
		}

		if err := c.FastAddInbound(tag, reqParams); err != nil {
			addErrCode = 1021
			addErrMsg = err.Error()
			return err
		}
		if reqUploadBps > 0 || reqDownloadBps > 0 {
			if bwErr := s.persistAndApplyInboundBandwidth(c.Type(), tag, reqUploadBps, reqDownloadBps); bwErr != nil {
				var autoOutboundTag string
				if trackAutoOutbound {
					if mp, ok := c.(container.InboundMetaProvider); ok {
						if meta, found := mp.GetInboundMeta(tag); found {
							autoOutboundTag = strings.TrimSpace(meta.OutboundTag)
						}
					}
				}
				if rmErr := c.RemoveInboundConfig(tag); rmErr != nil {
					log.Warn("rollback inbound after bandwidth limit failure failed",
						"container", string(c.Type()), "tag", tag, "err", rmErr)
				} else if autoOutboundTag != "" {
					if _, existed := preExistingOutbounds[autoOutboundTag]; !existed {
						if ob, found := om.GetOutbound(autoOutboundTag); found && ob.ManagedBy == contracts.OutboundManagedByChainInbound {
							otherRefs, otherErr := s.findInboundsReferencingOutbound(c, c.Type(), autoOutboundTag, tag)
							ruleRefs, ruleErr := s.findRoutingRulesReferencingOutbound(c, c.Type(), autoOutboundTag)
							if otherErr == nil && len(otherRefs) == 0 && ruleErr == nil && len(ruleRefs) == 0 {
								if rmOBErr := om.RemoveOutbound(ctx, autoOutboundTag); rmOBErr != nil && !errors.Is(rmOBErr, contracts.ErrOutboundNotFound) {
									log.Warn("rollback auto-created chain outbound after bandwidth limit failure failed",
										"container", string(c.Type()), "tag", tag, "outbound_tag", autoOutboundTag, "err", rmOBErr)
								}
							}
						}
					}
				}
				addErrCode = 600
				addErrMsg = fmt.Sprintf("configure inbound bandwidth failed: %v", bwErr)
				return bwErr
			}
		}
		if mp, ok := c.(container.InboundMetaProvider); ok {
			if meta, found := mp.GetInboundMeta(tag); found {
				fastAddInboundRsp.OutboundTag = strings.TrimSpace(meta.OutboundTag)
			}
		}
		return nil
	})
	if addErr != nil {
		if addErrCode != 0 {
			sanitizeURI := chainURI
			if sanitizeURI == "" {
				sanitizeURI = boundOutboundURI
			}
			fastAddInboundRsp.Code = addErrCode
			fastAddInboundRsp.Msg = client.SanitizeChainURIError(addErrMsg, sanitizeURI)
		} else {
			fastAddInboundRsp.Code = 1020
			fastAddInboundRsp.Msg = fmt.Sprintf("container %q (resolved from %q) not found or not enabled", ct, rawContainerType)
		}
	}
	return fastAddInboundRsp, nil
}

// resolveFastAddSecurity resolves the effective FastAddInbound security layer.
// Non-TLS protocols (shadowsocks/ss, socks5, http, snell) default to "none"
// when security is omitted instead of injecting security="tls" + self_signed=true,
// while preserving explicit security values such as security="tls".
func resolveFastAddSecurity(protocol, explicitSecurity string, isXtls bool) string {
	if s := strings.TrimSpace(explicitSecurity); s != "" {
		return s
	}
	if isXtls {
		return "xtls"
	}
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "shadowsocks", "ss", "socks5", "http", "snell":
		return "none"
	default:
		return "tls"
	}
}

// shouldSkipFastAddACME reports whether FastAddInbound already has a caller-supplied
// certificate source in extra_params and should skip ACME ObtainNewCert for domain.
func shouldSkipFastAddACME(extra map[string]string) bool {
	if len(extra) == 0 {
		return false
	}
	if isExtraBoolTrue(extra[protocolparams.KeySelfSigned]) {
		return true
	}
	if hasExplicitCertFiles(extra) {
		return true
	}
	if hasExplicitPEMCert(extra) || strings.EqualFold(strings.TrimSpace(extra[protocolparams.KeyCertSource]), "pem") {
		return true
	}
	return false
}

func isExtraBoolTrue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes":
		return true
	default:
		return false
	}
}

func hasExplicitCertFiles(extra map[string]string) bool {
	hasCert := strings.TrimSpace(extra[protocolparams.KeyCertFile]) != "" ||
		strings.TrimSpace(extra[protocolparams.KeyCertificateFile]) != ""
	hasKey := strings.TrimSpace(extra[protocolparams.KeyKeyFile]) != "" ||
		strings.TrimSpace(extra[protocolparams.KeyKeyFileAlias]) != ""
	return hasCert && hasKey
}

func hasExplicitPEMCert(extra map[string]string) bool {
	hasStdPEM := strings.TrimSpace(extra[protocolparams.KeyCertificatePEM]) != "" &&
		strings.TrimSpace(extra[protocolparams.KeyKeyPEM]) != ""
	hasAliasPEM := strings.TrimSpace(extra["cert_pem"]) != "" &&
		strings.TrimSpace(extra["key_pem"]) != ""
	return hasStdPEM || hasAliasPEM
}

func stringMapParam(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// certMgrAdapter turns the RPC layer's CertManager interface into the
// narrow params.CertManager shape. The adapter short-circuits to nil when
// the underlying manager doesn't expose GetCertFiles (test doubles); this
// disables the domain-cert-source path gracefully rather than crashing.
type certMgrAdapter struct {
	mgr CertManager
}

func newCertMgrAdapter(mgr CertManager) params.CertManager {
	if mgr == nil {
		return nil
	}
	return &certMgrAdapter{mgr: mgr}
}

func (a *certMgrAdapter) GetCert(domain string) *params.CertRecord {
	// The concrete certmgmt.Manager exposes GetCertFiles; test doubles
	// may not. Treat missing support as "no cert available" — callers
	// that needed domain resolution will see a clean not-found error
	// from params.FillDefaults rather than a panic here.
	g, ok := a.mgr.(interface {
		GetCertFiles(domain string) (certFile, keyFile string, ok bool)
	})
	if !ok {
		return nil
	}
	cf, kf, found := g.GetCertFiles(domain)
	if !found || cf == "" || kf == "" {
		return nil
	}
	return &params.CertRecord{CertFile: cf, KeyFile: kf}
}

// ListInbound returns all inbounds across all registered containers.
// Iterates every container type registered in ContainerMgr (polymorphic) so
// new container types (e.g. mihomo) are picked up without changing this handler.
// Each InboundInfo contains the container type and the inbound's unique name (tag).
//
// Result is sorted by (container, name) so scripts diffing the API output
// between calls don't see reshuffles caused by Go map iteration order.
func (s *EndNodeServer) ListInbound(ctx context.Context, req *proto.ListInboundReq) (*proto.ListInboundRsp, error) {
	rsp := &proto.ListInboundRsp{Code: 0}

	for _, ct := range s.containerMgr.Types() {
		c, ok := s.containerMgr.Get(ct)
		if !ok {
			continue
		}
		metaProvider, hasMeta := c.(container.InboundMetaProvider)
		for _, inb := range c.ListInboundConfigs() {
			info := &proto.InboundInfo{
				Container: string(ct),
				Name:      inb.Tag(),
			}
			info.UploadBps, info.DownloadBps = s.enrichInboundBandwidth(ct, inb.Tag())
			if hasMeta {
				if meta, ok := metaProvider.GetInboundMeta(inb.Tag()); ok {
					inboundType := meta.InboundType
					if inboundType == "" {
						inboundType = contracts.InboundTypeDirect
					}
					info.InboundType = string(inboundType)
					if len(meta.Groups) > 0 {
						info.Groups = append([]string(nil), meta.Groups...)
					}
					info.Remark = meta.Remark
					info.OutboundTag = strings.TrimSpace(meta.OutboundTag)
					if inboundType == contracts.InboundTypeChain && meta.ChainOutboundURI != "" {
						info.ChainProtocol, info.ChainTarget = chain.SummarizeURI(meta.ChainOutboundURI)
					}
					if inboundType == contracts.InboundTypeChain && meta.ChainRef != nil && !meta.ChainRef.IsEmpty() {
						info.ChainRef = &proto.ChainRef{
							ExitNodeId:     meta.ChainRef.ExitNodeID,
							ExitNodeName:   meta.ChainRef.ExitNodeName,
							ExitContainer:  meta.ChainRef.ExitContainer,
							ExitInboundTag: meta.ChainRef.ExitInboundTag,
							RelayId:        meta.ChainRef.RelayID,
						}
					}
				} else {
					info.InboundType = string(contracts.InboundTypeDirect)
				}
			} else {
				info.InboundType = string(contracts.InboundTypeDirect)
			}
			rsp.Inbounds = append(rsp.Inbounds, info)
		}
	}

	sort.Slice(rsp.Inbounds, func(i, j int) bool {
		if rsp.Inbounds[i].GetContainer() != rsp.Inbounds[j].GetContainer() {
			return rsp.Inbounds[i].GetContainer() < rsp.Inbounds[j].GetContainer()
		}
		return rsp.Inbounds[i].GetName() < rsp.Inbounds[j].GetName()
	})

	return rsp, nil
}

// DeleteInboundByName deletes an inbound identified by container type and name (tag).
// Dispatches polymorphically via ContainerMgr — works for any registered container
// type (xray / snell / hysteria / mihomo / future).
//
// Container contract asymmetry with FastAddInbound (intentional): FastAddInbound
// treats empty ContainerType as xray for backward compatibility with older
// xray-only callers. DeleteInboundByName requires a non-empty Container — an
// accidental empty field on a destructive op must not default to the biggest
// container. Callers who genuinely want the xray container should pass "xray"
// explicitly.
func (s *EndNodeServer) DeleteInboundByName(ctx context.Context, req *proto.DeleteInboundByNameReq) (*proto.InboundOpRsp, error) {
	rsp := &proto.InboundOpRsp{Code: 0}

	ct := contracts.NormalizeContainerType(req.GetContainer())
	if ct == "" {
		rsp.Code = 601
		rsp.Msg = "container is required"
		return rsp, nil
	}
	name := req.GetName()

	if name == "" {
		rsp.Code = 601
		rsp.Msg = "name is required"
		return rsp, nil
	}

	if s == nil || s.containerMgr == nil {
		rsp.Code = 601
		rsp.Msg = "container manager not initialized"
		return rsp, nil
	}

	s.inboundOpMu.Lock()

	var (
		boundOutboundTag  string
		legacyChainRef    *contracts.ChainRef
		outboundChainRef  *contracts.ChainRef
		listErr           error
		refCheckErr       error
		conflictMsg       string
		removeErr         error
		removeOutboundErr error
		relays            []*store.ChainRelayRecord
	)
	err := s.containerMgr.WithContainer(ct, func(c container.Container) error {
		if s.chainRelayMgr != nil {
			relays, listErr = s.chainRelayMgr.ListByInbound(ct, name)
			if listErr != nil {
				return listErr
			}
			if len(relays) > 0 && !req.GetForce() {
				refs := make([]string, 0, len(relays))
				hasOutboundRef := false
				for _, rel := range relays {
					if rel != nil && strings.HasPrefix(strings.TrimSpace(rel.SourceInboundTag), "outbound:") {
						hasOutboundRef = true
					}
					if refStr := formatChainRelayRef(rel); refStr != "" {
						refs = append(refs, refStr)
					}
				}
				if hasOutboundRef {
					conflictMsg = fmt.Sprintf("inbound %s:%s is referenced by active chain inbound(s) or outbound(s): %s; delete upstream chain inbound(s) or outbound(s) first or pass force=true", ct, name, strings.Join(refs, ", "))
				} else {
					conflictMsg = fmt.Sprintf("inbound %s:%s is referenced by active chain inbound(s): %s; delete upstream chain inbound(s) first or pass force=true", ct, name, strings.Join(refs, ", "))
				}
				return fmt.Errorf("%s", conflictMsg)
			}
		}

		if mp, ok := c.(container.InboundMetaProvider); ok {
			if meta, found := mp.GetInboundMeta(name); found {
				boundOutboundTag = strings.TrimSpace(meta.OutboundTag)
				if boundOutboundTag == "" && meta.ChainRef != nil && !meta.ChainRef.IsEmpty() {
					legacyChainRef = meta.ChainRef.Clone()
				}
			}
		}

		// Pre-check shared outbound references (inbounds and routing rules) BEFORE
		// deleting the inbound so neither the inbound nor the outbound is removed on conflict.
		if req.GetDeleteOutbound() && boundOutboundTag != "" {
			var (
				otherRefs []string
				ruleRefs  []string
			)
			otherRefs, refCheckErr = s.findInboundsReferencingOutbound(c, ct, boundOutboundTag, name)
			if refCheckErr != nil {
				return refCheckErr
			}
			ruleRefs, refCheckErr = s.findRoutingRulesReferencingOutbound(c, ct, boundOutboundTag)
			if refCheckErr != nil {
				return refCheckErr
			}
			if len(otherRefs) > 0 || len(ruleRefs) > 0 {
				conflictMsg = formatOutboundRefConflict(ct, boundOutboundTag, otherRefs, ruleRefs, true)
				return fmt.Errorf("%s", conflictMsg)
			}
		}

		removeErr = c.RemoveInboundConfig(name)
		if removeErr != nil {
			return removeErr
		}
		s.cleanupInboundBandwidth(ct, name)

		if s.chainRelayMgr != nil && len(relays) > 0 {
			if revokeErr := s.chainRelayMgr.RevokeByInbound(ct, name); revokeErr != nil {
				log.Warn("revoke chain relays after forced inbound delete failed",
					"container", string(ct), "name", name, "err", revokeErr)
			}
		}

		if req.GetDeleteOutbound() && boundOutboundTag != "" {
			if om, ok := c.(container.OutboundManager); ok {
				var candidateRef *contracts.ChainRef
				if ob, found := om.GetOutbound(boundOutboundTag); found && ob.ChainRef != nil && !ob.ChainRef.IsEmpty() {
					candidateRef = ob.ChainRef.Clone()
				}
				if rmErr := om.RemoveOutbound(ctx, boundOutboundTag); rmErr != nil && !errors.Is(rmErr, contracts.ErrOutboundNotFound) {
					removeOutboundErr = rmErr
					return rmErr
				}
				outboundChainRef = candidateRef
			}
		}
		return nil
	})
	if err != nil {
		s.inboundOpMu.Unlock()
		if listErr != nil {
			rsp.Code = 601
			rsp.Msg = fmt.Sprintf("check chain relay references failed: %v", listErr)
			return rsp, nil
		}
		if refCheckErr != nil {
			rsp.Code = 601
			rsp.Msg = fmt.Sprintf("check outbound references failed: %v", refCheckErr)
			return rsp, nil
		}
		if conflictMsg != "" {
			rsp.Code = 602
			rsp.Msg = conflictMsg
			return rsp, nil
		}
		if removeErr != nil {
			errMsg := fmt.Sprintf("delete inbound failed: %v", removeErr)
			log.Error("DeleteInboundByName failed", "container", req.GetContainer(), "name", name, "err", removeErr)
			rsp.Code = 601
			rsp.Msg = errMsg
			return rsp, nil
		}
		if removeOutboundErr != nil {
			sanitized := client.SanitizeChainURIError(removeOutboundErr.Error(), "")
			errMsg := fmt.Sprintf("delete bound outbound %s failed: %s", boundOutboundTag, sanitized)
			log.Error("DeleteInboundByName remove bound outbound failed", "container", req.GetContainer(), "name", name, "outbound_tag", boundOutboundTag, "err", sanitized)
			rsp.Code = 601
			rsp.Msg = errMsg
			return rsp, nil
		}
		rsp.Code = 601
		rsp.Msg = fmt.Sprintf("container %q not found", req.GetContainer())
		return rsp, nil
	}

	// Release inboundOpMu BEFORE cascade gRPC I/O so remote network calls never block local inbound mutations.
	s.inboundOpMu.Unlock()

	if outboundChainRef != nil && strings.TrimSpace(outboundChainRef.RelayID) != "" {
		s.cascadeRevokeChainRelay(outboundChainRef)
	} else if legacyChainRef != nil && strings.TrimSpace(legacyChainRef.RelayID) != "" {
		s.cascadeRevokeChainRelay(legacyChainRef)
	}

	log.Info("DeleteInboundByName success", "container", req.GetContainer(), "name", name)
	return rsp, nil
}

// findInboundsReferencingOutbound returns the sorted, deduplicated list of inbound
// tags in (c, ct) referencing outboundTag across both live container metadata and
// InboundStore (when configured). It excludes excludeInbound when non-empty and
// fails closed if InboundStore returns an error.
func (s *EndNodeServer) findInboundsReferencingOutbound(c container.Container, ct contracts.ContainerType, outboundTag, excludeInbound string) ([]string, error) {
	outboundTag = strings.TrimSpace(outboundTag)
	excludeInbound = strings.TrimSpace(excludeInbound)
	if outboundTag == "" {
		return nil, nil
	}

	seen := make(map[string]struct{})
	addTag := func(raw string) {
		tag := strings.TrimSpace(raw)
		if tag == "" || (excludeInbound != "" && tag == excludeInbound) {
			return
		}
		seen[tag] = struct{}{}
	}

	if c != nil {
		if mp, ok := c.(container.InboundMetaProvider); ok {
			for _, inb := range c.ListInboundConfigs() {
				if inb == nil {
					continue
				}
				if meta, found := mp.GetInboundMeta(inb.Tag()); found && strings.TrimSpace(meta.OutboundTag) == outboundTag {
					addTag(inb.Tag())
				}
			}
		}
	}

	if s != nil && s.inboundStore != nil {
		recs, err := s.inboundStore.ListByOutbound(string(ct), outboundTag)
		if err != nil {
			return nil, err
		}
		for _, rec := range recs {
			if rec != nil {
				addTag(rec.Tag)
			}
		}
	}

	if len(seen) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(seen))
	for tag := range seen {
		out = append(out, tag)
	}
	sort.Strings(out)
	return out, nil
}

func protoChainRefToContracts(ref *proto.ChainRef) *contracts.ChainRef {
	if ref == nil {
		return nil
	}
	out := &contracts.ChainRef{
		ExitNodeID:     strings.TrimSpace(ref.GetExitNodeId()),
		ExitNodeName:   strings.TrimSpace(ref.GetExitNodeName()),
		ExitContainer:  strings.TrimSpace(string(contracts.NormalizeContainerType(ref.GetExitContainer()))),
		ExitInboundTag: strings.TrimSpace(ref.GetExitInboundTag()),
		RelayID:        strings.TrimSpace(ref.GetRelayId()),
	}
	if out.IsEmpty() {
		return nil
	}
	return out
}

func formatChainRelayRef(rec *store.ChainRelayRecord) string {
	if rec == nil {
		return ""
	}
	srcNode := strings.TrimSpace(rec.SourceNodeName)
	if srcNode == "" {
		srcNode = strings.TrimSpace(rec.SourceNodeID)
	}
	srcTag := strings.TrimSpace(rec.SourceInboundTag)
	switch {
	case srcNode != "" && srcTag != "":
		return srcNode + ":" + srcTag
	case srcTag != "":
		return srcTag
	case srcNode != "":
		return srcNode + ":" + rec.RelayID
	default:
		return rec.RelayID
	}
}

// SetInboundGroups updates the allowed user groups on an existing inbound
// (non-empty overrides node.groups; empty inherits node.groups).
func (s *EndNodeServer) SetInboundGroups(ctx context.Context, req *proto.SetInboundGroupsReq) (*proto.InboundOpRsp, error) {
	rsp := &proto.InboundOpRsp{Code: 0}

	containerType := strings.TrimSpace(req.GetContainer())
	ct := contracts.NormalizeContainerType(containerType)
	if ct == "" {
		rsp.Code = 600
		rsp.Msg = "container is required"
		return rsp, nil
	}
	name := strings.TrimSpace(req.GetName())
	if name == "" {
		rsp.Code = 600
		rsp.Msg = "name is required"
		return rsp, nil
	}
	groups, err := contracts.NormalizeGroups(req.GetGroups())
	if err != nil {
		rsp.Code = 600
		rsp.Msg = fmt.Sprintf("invalid groups: %v", err)
		return rsp, nil
	}

	if s == nil || s.containerMgr == nil {
		rsp.Code = 600
		rsp.Msg = fmt.Sprintf("container %q (resolved from %q) not found or not enabled", ct, containerType)
		return rsp, nil
	}

	s.inboundOpMu.Lock()
	defer s.inboundOpMu.Unlock()

	var (
		errCode int32
		errMsg  string
	)
	err = s.containerMgr.WithContainer(ct, func(c container.Container) error {
		updater, ok := c.(container.InboundGroupUpdater)
		if !ok {
			errCode = 600
			errMsg = fmt.Sprintf("container %s does not support inbound group updates", containerType)
			return fmt.Errorf("%s", errMsg)
		}
		if uErr := updater.SetInboundGroups(name, groups); uErr != nil {
			errCode = 601
			errMsg = fmt.Sprintf("set inbound groups failed: %v", uErr)
			return uErr
		}
		return nil
	})
	if err != nil {
		if errCode != 0 {
			rsp.Code = errCode
			rsp.Msg = errMsg
		} else {
			rsp.Code = 600
			rsp.Msg = fmt.Sprintf("container %q (resolved from %q) not found or not enabled", ct, containerType)
		}
		return rsp, nil
	}

	log.Info("SetInboundGroups success", "container", containerType, "name", name, "groups", groups)
	return rsp, nil
}

func (s *EndNodeServer) inboundTagExistsAnywhere(tag string) (contracts.ContainerType, bool) {
	if s == nil || tag == "" {
		return "", false
	}
	if s.containerMgr != nil {
		for _, ct := range s.containerMgr.Types() {
			c, ok := s.containerMgr.Get(ct)
			if !ok {
				continue
			}
			if inb, err := c.GetInboundConfig(tag); err == nil && inb != nil {
				return ct, true
			}
		}
	}
	if s.inboundStore != nil {
		rec, err := s.inboundStore.Get(tag)
		if err != nil {
			log.Warn("check inbound tag in store failed", "tag", tag, "err", err)
			return "", false
		}
		if rec != nil {
			return contracts.ContainerType(rec.ContainerType), true
		}
	}
	return "", false
}

// inboundTagConflictsForFastAdd checks whether tag collides with any existing
// inbound across registered containers or InboundStore. It allows re-enabling
// a disabled Mode A record (stored with enabled=false in NativeJSON) when the
// request targets the same container and is not creating a chain inbound, while
// still rejecting cross-container collisions, enabled duplicates, and failing
// closed if InboundStore returns a read/corruption error.
func (s *EndNodeServer) inboundTagConflictsForFastAdd(tag string, targetCT contracts.ContainerType, inboundType contracts.InboundType) (contracts.ContainerType, bool, error) {
	if s == nil || tag == "" {
		return "", false, nil
	}
	if s.containerMgr != nil {
		for _, ct := range s.containerMgr.Types() {
			c, ok := s.containerMgr.Get(ct)
			if !ok {
				continue
			}
			if inb, err := c.GetInboundConfig(tag); err == nil && inb != nil {
				return ct, true, nil
			}
		}
	}
	if s.inboundStore != nil {
		rec, err := s.inboundStore.Get(tag)
		if err != nil {
			log.Warn("check inbound tag in store failed (fail-closed)", "tag", tag, "err", err)
			return "", false, err
		}
		if rec != nil {
			if inboundType != contracts.InboundTypeChain &&
				contracts.ContainerType(rec.ContainerType) == targetCT &&
				isStoredInboundDisabled(rec) {
				return "", false, nil
			}
			return contracts.ContainerType(rec.ContainerType), true, nil
		}
	}
	return "", false, nil
}

func isStoredInboundDisabled(rec *store.InboundRecord) bool {
	if rec == nil || len(rec.NativeJSON) == 0 {
		return false
	}
	var data map[string]any
	if err := json.Unmarshal(rec.NativeJSON, &data); err != nil {
		return false
	}
	enabled, ok := data["enabled"].(bool)
	return ok && !enabled
}

func generateInboundTag(protocol string, inboundType contracts.InboundType) (string, error) {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	suffix := hex.EncodeToString(raw[:])
	if inboundType == contracts.InboundTypeChain {
		return fmt.Sprintf("%s-chain-%s", protocol, suffix), nil
	}
	return fmt.Sprintf("%s-%s", protocol, suffix), nil
}

func (s *EndNodeServer) buildChainAddressPolicy() chain.AddressPolicy {
	reservedPorts := map[uint32]struct{}{
		62789: {}, // xray default gRPC API
		9999:  {}, // hysteria default traffic stats API
		9090:  {}, // default rpc_port / legacy mihomo external controller
		19090: {}, // mihomo default external controller
	}
	if s.cfg.HttpPort > 0 {
		reservedPorts[uint32(s.cfg.HttpPort)] = struct{}{}
	}
	if s.cfg.RpcPort > 0 {
		reservedPorts[uint32(s.cfg.RpcPort)] = struct{}{}
	}
	if s.Port > 0 {
		reservedPorts[uint32(s.Port)] = struct{}{}
	}
	if s.containerMgr != nil {
		for _, ct := range s.containerMgr.Types() {
			c, ok := s.containerMgr.Get(ct)
			if !ok {
				continue
			}
			for _, inb := range c.ListInboundConfigs() {
				if inb != nil && inb.Port() > 0 {
					reservedPorts[inb.Port()] = struct{}{}
				}
			}
		}
	}

	policy := chain.AddressPolicy{
		AllowLoopback: s.cfg.AllowLoopbackChainTarget,
		LocalHosts:    collectLocalHosts(s.cfg, s.Host),
		ReservedPorts: reservedPorts,
	}
	if s.userMgr != nil {
		if fm := s.userMgr.GetForwardManager(); fm != nil {
			policy.IsPortAllocated = func(port uint32) bool {
				if checker, ok := fm.(interface{ IsPortAllocated(uint32) bool }); ok {
					return checker.IsPortAllocated(port)
				}
				if checker, ok := fm.(interface{ IsAllocated(uint32) bool }); ok {
					return checker.IsAllocated(port)
				}
				for _, r := range fm.GetAllRules() {
					if r.ListenPort == port {
						return true
					}
				}
				return false
			}
		}
	}
	return policy
}

func collectLocalHosts(cfg appconfig.EndNodeConfig, serverHost string) []string {
	seen := make(map[string]struct{})
	var hosts []string
	addHost := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if host, _, err := net.SplitHostPort(raw); err == nil {
			raw = strings.TrimSpace(host)
		}
		raw = strings.Trim(raw, "[]")
		if raw == "" || raw == "0.0.0.0" || raw == "::" {
			return
		}
		key := strings.ToLower(raw)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		hosts = append(hosts, raw)
	}

	addHost(cfg.ProxyHost)
	addHost(cfg.Listen)
	addHost(cfg.HttpListen)
	addHost(serverHost)

	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsUnspecified() {
				continue
			}
			addHost(ip.String())
		}
	}
	return hosts
}
