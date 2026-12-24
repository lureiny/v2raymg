package client

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/lureiny/v2raymg/pkg/cluster"
	"github.com/lureiny/v2raymg/pkg/common/rpc"
	"github.com/lureiny/v2raymg/pkg/log"
	"github.com/lureiny/v2raymg/pkg/proxy/core/chain"
	"github.com/lureiny/v2raymg/pkg/rpc/proto"
	"google.golang.org/grpc"
	pb "google.golang.org/protobuf/proto"
)

const MaxConcurrencyClientNum = 64

type ReqToEndNodeFunc func(context.Context, []byte, proto.EndNodeAccessClient, *proto.NodeAuthInfo, string) (interface{}, error)

var reqFuncMap = map[ReqToEndNodeType]ReqToEndNodeFunc{}

func init() {
	// add user
	registerReqToEndNodeFunc(AddUsersReqType, ReqAddUsers)
	// delete user
	registerReqToEndNodeFunc(DeleteUsersReqType, ReqDeleteUsers)
	// update user
	registerReqToEndNodeFunc(UpdateUsersReqType, ReqUpdateUsers)
	// reset user
	registerReqToEndNodeFunc(ResetUserReqType, ReqResetUser)
	// reset user traffic
	registerReqToEndNodeFunc(ResetUserTrafficReqType, ReqResetUserTraffic)
	// get sub
	registerReqToEndNodeFunc(GetSubReqType, ReqGetSub)
	// get bandwidth stats
	registerReqToEndNodeFunc(GetBandWidthStatsReqType, ReqGetBandwidthStats)
	// add inbound
	registerReqToEndNodeFunc(AddInboundReqType, ReqAddInbound)
	// get users
	registerReqToEndNodeFunc(GetUsersReqType, ReqGetUsers)
	// get inbound
	registerReqToEndNodeFunc(GetInboundReqType, ReqGetInbound)
	// update proxy
	registerReqToEndNodeFunc(UpdateProxyReqType, ReqUpdateProxy)
	// obtain new cert
	registerReqToEndNodeFunc(ObtainNewCertType, ReqObtainNewCert)
	// fast add inbound
	registerReqToEndNodeFunc(FastAddInboundType, ReqFastAddInbound)
	// Transfer Cert
	registerReqToEndNodeFunc(TransferCertType, ReqTransferCert)
	// get certs
	registerReqToEndNodeFunc(GetCertsType, ReqGetCerts)
	// get ping metric
	registerReqToEndNodeFunc(GetPingMetricType, ReqGetPingMetric)
	// register node
	registerReqToEndNodeFunc(RegisterNodeType, ReqRegisterNode)
	// register set ping chck
	registerReqToEndNodeFunc(SetPingCheckType, ReqSetPingCheck)
	// register get node metric
	registerReqToEndNodeFunc(GetNodeMetricType, ReqGetNodeMetric)
	// list inbound
	registerReqToEndNodeFunc(ListInboundReqType, ReqListInbound)
	// delete inbound by name
	registerReqToEndNodeFunc(DeleteInboundByNameReqType, ReqDeleteInboundByName)
	// get node groups
	registerReqToEndNodeFunc(GetNodeGroupsReqType, ReqGetNodeGroups)
	// set node groups
	registerReqToEndNodeFunc(SetNodeGroupsReqType, ReqSetNodeGroups)
	// upsert cluster users
	registerReqToEndNodeFunc(UpsertClusterUsersReqType, ReqUpsertClusterUsers)
	// get status
	registerReqToEndNodeFunc(GetStatusReqType, ReqGetStatus)
	// get profile
	registerReqToEndNodeFunc(GetProfileReqType, ReqGetProfile)
	// delete cert
	registerReqToEndNodeFunc(DeleteCertReqType, ReqDeleteCert)
	// rotate inbound port
	registerReqToEndNodeFunc(RotateInboundPortReqType, ReqRotateInboundPort)
	// rotate all ports
	registerReqToEndNodeFunc(RotateAllPortsReqType, ReqRotateAllPorts)
	// reset auth token
	registerReqToEndNodeFunc(ResetAuthTokenReqType, ReqResetAuthToken)
	// containers
	registerReqToEndNodeFunc(GetContainersReqType, ReqGetContainers)
	registerReqToEndNodeFunc(SetContainerEnabledReqType, ReqSetContainerEnabled)
	// set inbound groups
	registerReqToEndNodeFunc(SetInboundGroupsReqType, ReqSetInboundGroups)
	// chain relay
	registerReqToEndNodeFunc(ProvisionChainRelayReqType, ReqProvisionChainRelay)
	registerReqToEndNodeFunc(RevokeChainRelayReqType, ReqRevokeChainRelay)
	// outbound
	registerReqToEndNodeFunc(AddOutboundReqType, ReqAddOutbound)
	registerReqToEndNodeFunc(UpdateOutboundReqType, ReqUpdateOutbound)
	registerReqToEndNodeFunc(DeleteOutboundReqType, ReqDeleteOutbound)
	registerReqToEndNodeFunc(ListOutboundsReqType, ReqListOutbounds)
	// routing rule
	registerReqToEndNodeFunc(AddRoutingRuleReqType, ReqAddRoutingRule)
	registerReqToEndNodeFunc(UpdateRoutingRuleReqType, ReqUpdateRoutingRule)
	registerReqToEndNodeFunc(DeleteRoutingRuleReqType, ReqDeleteRoutingRule)
	registerReqToEndNodeFunc(ListRoutingRulesReqType, ReqListRoutingRules)
	registerReqToEndNodeFunc(RefreshRoutingRulesReqType, ReqRefreshRoutingRules)
	// bandwidth limit
	registerReqToEndNodeFunc(GetNodeBandwidthReqType, ReqGetNodeBandwidth)
	registerReqToEndNodeFunc(SetNodeBandwidthReqType, ReqSetNodeBandwidth)
	registerReqToEndNodeFunc(SetInboundBandwidthReqType, ReqSetInboundBandwidth)
}

func registerReqToEndNodeFunc(reqType ReqToEndNodeType, f ReqToEndNodeFunc) {
	reqFuncMap[reqType] = f
}

// 控制全局rpc请求数
var ch = make(chan struct{}, MaxConcurrencyClientNum)

type EndNodeClient struct {
	nodes     []*cluster.Node
	localNode *cluster.LocalNode
}

// NewEndNodeClient ...
func NewEndNodeClient(nodes []*cluster.Node, localNode *cluster.LocalNode) *EndNodeClient {
	if nodes == nil {
		return nil
	}

	if localNode == nil {
		return nil
	}
	endNodeClient := &EndNodeClient{}
	endNodeClient.nodes = nodes
	endNodeClient.localNode = localNode
	return endNodeClient
}

func processUserOpRsp(rsp *proto.UserOpRsp, err error) (interface{}, error) {
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return nil, nil
}

func ReqRegisterNode(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	registerNodeReq := &proto.RegisterNodeReq{}
	if err := pb.Unmarshal(reqData, registerNodeReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to register node req > %v", reqData, err)
	}
	registerNodeReq.NodeAuthInfo = nodeAuthInfo
	return endNodeAccessClient.RegisterNode(ctx, registerNodeReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
}

func ReqHeartBeat(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	heartBeatReq := &proto.HeartBeatReq{}
	if err := pb.Unmarshal(reqData, heartBeatReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to heart beat req > %v", reqData, err)
	}
	heartBeatReq.NodeAuthInfo = nodeAuthInfo
	return endNodeAccessClient.HeartBeat(ctx, heartBeatReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
}

func ReqAddUsers(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	addUsersReq := &proto.UserOpReq{}
	if err := pb.Unmarshal(reqData, addUsersReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to add users req > %v", reqData, err)
	}

	addUsersReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.AddUsers(ctx, addUsersReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	return processUserOpRsp(rsp, err)
}

func ReqDeleteUsers(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	deleteUsersReq := &proto.UserOpReq{}
	if err := pb.Unmarshal(reqData, deleteUsersReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to delete users req > %v", reqData, err)
	}

	deleteUsersReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.DeleteUsers(ctx, deleteUsersReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	return processUserOpRsp(rsp, err)
}

func ReqUpdateUsers(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	updateUsersReq := &proto.UserOpReq{}
	if err := pb.Unmarshal(reqData, updateUsersReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to update users req > %v", reqData, err)
	}

	updateUsersReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.UpdateUsers(ctx, updateUsersReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	return processUserOpRsp(rsp, err)
}

func ReqResetUser(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	resetUserReq := &proto.UserOpReq{}
	if err := pb.Unmarshal(reqData, resetUserReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to reset users req > %v", reqData, err)
	}

	resetUserReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.ResetUser(ctx, resetUserReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	return processUserOpRsp(rsp, err)
}

func ReqResetUserTraffic(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.UserOpReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to reset user traffic req > %v", reqData, err)
	}

	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.ResetUserTraffic(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	return processUserOpRsp(rsp, err)
}

func ReqGetSub(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	getSubReq := &proto.GetSubReq{}
	if err := pb.Unmarshal(reqData, getSubReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to get sub req > %v", reqData, err)
	}

	getSubReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetSub(ctx, getSubReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp, nil
}

func ReqGetBandwidthStats(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	getBandWidthStatsReq := &proto.GetBandwidthStatsReq{}
	if err := pb.Unmarshal(reqData, getBandWidthStatsReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to get badnwidth stats req > %v", reqData, err)
	}

	getBandWidthStatsReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetBandWidthStats(ctx, getBandWidthStatsReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return []*proto.Stats{}, err
	}
	if rsp.GetCode() != 0 {
		return []*proto.Stats{}, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp.GetStats(), nil

}

func ReqAddInbound(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	addInboundReq := &proto.InboundOpReq{}
	if err := pb.Unmarshal(reqData, addInboundReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to add inbound req > %v", reqData, err)
	}

	addInboundReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.AddInbound(ctx, addInboundReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return nil, nil
}

func ReqGetUsers(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	getUsersReq := &proto.GetUsersReq{}
	if err := pb.Unmarshal(reqData, getUsersReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to GetUsersReq > %v", reqData, err)
	}

	getUsersReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetUsers(ctx, getUsersReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp.GetUsers(), nil
}

func ReqGetInbound(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	getInboundReq := &proto.GetInboundReq{}
	if err := pb.Unmarshal(reqData, getInboundReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to GetInboundReq > %v", reqData, err)
	}

	getInboundReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetInbound(ctx, getInboundReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return "", err
	}
	if rsp.GetCode() != 0 {
		return "", fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp.GetData(), nil
}

func ReqUpdateProxy(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	updateProxyReq := &proto.UpdateProxyReq{}
	if err := pb.Unmarshal(reqData, updateProxyReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to UpdateProxyReq > %v", reqData, err)
	}

	updateProxyReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.UpdateProxy(ctx, updateProxyReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return nil, nil
}

func ReqObtainNewCert(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	obtainNewCertReq := &proto.ObtainNewCertReq{}
	if err := pb.Unmarshal(reqData, obtainNewCertReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to ObtainNewCertReq > %v", reqData, err)
	}

	obtainNewCertReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.ObtainNewCert(ctx, obtainNewCertReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return nil, nil
}

func ReqFastAddInbound(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	fastAddInboundReq := &proto.FastAddInboundReq{}
	if err := pb.Unmarshal(reqData, fastAddInboundReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to FastAddInboundReq > %v", reqData, err)
	}

	fastAddInboundReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.FastAddInbound(ctx, fastAddInboundReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		if sanitized := SanitizeChainURIError(err.Error(), fastAddInboundReq.GetChainUri()); sanitized != err.Error() {
			return nil, fmt.Errorf("%s", sanitized)
		}
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", SanitizeChainURIError(rsp.GetMsg(), fastAddInboundReq.GetChainUri()))
	}
	return rsp, nil
}

func ReqTransferCert(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	transferCertReq := &proto.TransferCertReq{}
	if err := pb.Unmarshal(reqData, transferCertReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to TransferCertReq > %v", reqData, err)
	}

	transferCertReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.TransferCert(ctx, transferCertReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return nil, nil
}

func ReqGetCerts(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	getCertsReq := &proto.GetCertsReq{}
	if err := pb.Unmarshal(reqData, getCertsReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to GetCertsReq > %v", reqData, err)
	}

	getCertsReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetCerts(ctx, getCertsReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp.GetCerts(), nil
}

func ReqDeleteCert(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	deleteCertReq := &proto.DeleteCertReq{}
	if err := pb.Unmarshal(reqData, deleteCertReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to DeleteCertReq > %v", reqData, err)
	}

	deleteCertReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.DeleteCert(ctx, deleteCertReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return nil, nil
}

func ReqGetPingMetric(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	getPingMetricReq := &proto.GetPingMetricReq{}
	if err := pb.Unmarshal(reqData, getPingMetricReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to GetPingMetricReq > %v", reqData, err)
	}

	getPingMetricReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetPingMetric(ctx, getPingMetricReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp.GetMetric(), nil
}

func ReqSetPingCheck(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	setPingCheckReq := &proto.SetPingCheckReq{}
	if err := pb.Unmarshal(reqData, setPingCheckReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to SetPingCheckReq > %v", reqData, err)
	}

	setPingCheckReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.SetPingCheck(ctx, setPingCheckReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return nil, nil
}
func ReqGetNodeMetric(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	getNodeMetricReq := &proto.GetNodeMetricReq{}
	if err := pb.Unmarshal(reqData, getNodeMetricReq); err != nil {
		return nil, fmt.Errorf("can't unmarshal req[%v] to getNodeMetricReq > %v", reqData, err)
	}

	getNodeMetricReq.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetNodeMetric(ctx, getNodeMetricReq, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp.GetNodeMetrics(), nil
}

func getReqAndCallbakcFunc(reqType ReqToEndNodeType) ReqToEndNodeFunc {
	if reqFunc, ok := reqFuncMap[reqType]; ok {
		return reqFunc
	}
	return nil
}

func (c *EndNodeClient) ReqToMultiEndNodeServer(ctx context.Context, reqType ReqToEndNodeType, req interface{}, token string) (succList map[string]interface{}, failedList map[string]string, err error) {
	succList = map[string]interface{}{}
	failedList = map[string]string{}
	err = nil
	wg := &sync.WaitGroup{}
	lock := sync.Mutex{}
	reqData, err := pb.Marshal(req.(pb.Message))
	if err != nil {
		err = fmt.Errorf("req message can't marshal > %v, Req: %v", err, req)
		return
	}
	reqFunc := getReqAndCallbakcFunc(reqType)
	if reqFunc == nil {
		err = fmt.Errorf("unsupport req type: %v, Req: %v", reqType, req)
		return
	}
	for _, node := range c.nodes {
		if node == nil {
			continue
		}
		if reqType != RegisterNodeType && !node.RegisteredRemote() {
			nodeKey := node.GetName()
			if nodeKey == "" && node.Node != nil {
				nodeKey = net.JoinHostPort(node.GetHost(), strconv.Itoa(int(node.GetPort())))
			}
			lock.Lock()
			failedList[nodeKey] = "node not registered with cluster yet"
			lock.Unlock()
			continue
		}
		ch <- struct{}{}
		wg.Add(1)
		go func(n *cluster.Node) {
			defer func() {
				<-ch
				wg.Done()
			}()
			conn, err := n.GetGrpcClientConn()
			if err != nil {
				lock.Lock()
				failedList[n.Name] = err.Error()
				lock.Unlock()
				return
			}
			endNodeAccessClient := proto.NewEndNodeAccessClient(conn)
			// Per-call anti-replay stamp; dest bound to the target node so a
			// captured frame can't be replayed to a different node.
			nodeAuthInfo := NewNodeAuthInfo(n.GetOutToken(), &c.localNode.Node, n.Node)
			reqCtx := NewContext()
			if ctx != nil {
				reqCtx = ctx
			}
			result, err := reqFunc(reqCtx, reqData, endNodeAccessClient, nodeAuthInfo, token)
			if err != nil {
				log.Error("rpc request to end node failed",
					"err", err.Error(),
					"dst", fmt.Sprintf("%s:%d", n.Host, n.Port),
					"node", n.Name,
					"reqType", reqType,
				)
				lock.Lock()
				failedList[n.Name] = err.Error()
				lock.Unlock()
				return
			}
			lock.Lock()
			succList[n.Name] = result
			lock.Unlock()
		}(node)
	}
	wg.Wait()
	return
}

func ReqListInbound(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.ListInboundReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to ListInboundReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.ListInbound(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp.GetInbounds(), nil
}

func ReqDeleteInboundByName(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.DeleteInboundByNameReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to DeleteInboundByNameReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.DeleteInboundByName(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		if rsp.GetCode() == 602 {
			msg := rsp.GetMsg()
			if msg == "" {
				msg = "inbound is referenced by active chain inbound(s)"
			}
			return nil, fmt.Errorf("[code=602] %s", msg)
		}
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return "Succ", nil
}

func ReqGetNodeGroups(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.GetNodeGroupsReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to GetNodeGroupsReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetNodeGroups(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp.GetGroups(), nil
}

func ReqSetNodeGroups(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.SetNodeGroupsReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to SetNodeGroupsReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.SetNodeGroups(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return nil, nil
}

func ReqUpsertClusterUsers(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.UpsertClusterUsersReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to UpsertClusterUsersReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.UpsertClusterUsers(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return nil, nil
}

func ReqGetStatus(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.GetStatusReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to GetStatusReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetStatus(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp.GetStatus(), nil
}

func ReqGetProfile(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.GetProfileReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to GetProfileReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetProfile(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp, nil
}

// ReqRotateInboundPort always returns the full response (including business error code)
// so the HTTP handler can distinguish RPC transport failure from business failure.
func ReqRotateInboundPort(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.RotateInboundPortReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to RotateInboundPortReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.RotateInboundPort(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	return rsp, nil
}

// ReqRotateAllPorts always returns the full response (including partial success with code=300)
// so the HTTP handler can forward the ports map even on partial failure.
func ReqRotateAllPorts(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.RotateAllPortsReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to RotateAllPortsReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.RotateAllPorts(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	return rsp, nil
}

func ReqResetAuthToken(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.ResetAuthTokenReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to ResetAuthTokenReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.ResetAuthToken(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp, nil
}

func ReqGetContainers(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.GetContainersReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to GetContainersReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetContainers(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp, nil
}

func ReqSetContainerEnabled(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.SetContainerEnabledReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to SetContainerEnabledReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.SetContainerEnabled(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return rsp, nil
}

func ReqSetInboundGroups(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.SetInboundGroupsReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to SetInboundGroupsReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.SetInboundGroups(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, fmt.Errorf("%s", rsp.GetMsg())
	}
	return nil, nil
}

// ReqProvisionChainRelay invokes ProvisionChainRelay on a target exit node and
// returns the full response when Code == 0. Never logs outbound_uri.
func ReqProvisionChainRelay(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.ProvisionChainRelayReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to ProvisionChainRelayReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.ProvisionChainRelay(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		if sanitized := SanitizeChainURIError(err.Error(), ""); sanitized != err.Error() {
			return nil, fmt.Errorf("%s", sanitized)
		}
		return nil, err
	}
	if rsp.GetCode() != 0 {
		msg := SanitizeChainURIError(rsp.GetMsg(), "")
		if msg == "" {
			msg = fmt.Sprintf("provision chain relay failed with code %d", rsp.GetCode())
		}
		return nil, fmt.Errorf("%s", msg)
	}
	return rsp, nil
}

// ReqRevokeChainRelay invokes RevokeChainRelay on a target exit node.
func ReqRevokeChainRelay(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.RevokeChainRelayReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to RevokeChainRelayReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.RevokeChainRelay(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		msg := SanitizeChainURIError(rsp.GetMsg(), "")
		if msg == "" {
			msg = fmt.Sprintf("revoke chain relay failed with code %d", rsp.GetCode())
		}
		return nil, fmt.Errorf("%s", msg)
	}
	return nil, nil
}

func formatOutboundRPCErr(code int32, msg, rawURI string) error {
	clean := SanitizeChainURIError(msg, rawURI)
	if clean == "" {
		clean = fmt.Sprintf("outbound rpc failed with code %d", code)
	}
	return fmt.Errorf("[code=%d] %s", code, clean)
}

// ReqAddOutbound invokes AddOutbound on a target node. Never leaks raw uri or credentials.
func ReqAddOutbound(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.OutboundOpReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to OutboundOpReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.AddOutbound(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		if sanitized := SanitizeChainURIError(err.Error(), req.GetUri()); sanitized != err.Error() {
			return nil, fmt.Errorf("%s", sanitized)
		}
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatOutboundRPCErr(rsp.GetCode(), rsp.GetMsg(), req.GetUri())
	}
	return rsp, nil
}

// ReqUpdateOutbound invokes UpdateOutbound on a target node. Never leaks raw uri or credentials.
func ReqUpdateOutbound(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.OutboundOpReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to OutboundOpReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.UpdateOutbound(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		if sanitized := SanitizeChainURIError(err.Error(), req.GetUri()); sanitized != err.Error() {
			return nil, fmt.Errorf("%s", sanitized)
		}
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatOutboundRPCErr(rsp.GetCode(), rsp.GetMsg(), req.GetUri())
	}
	return rsp, nil
}

// ReqDeleteOutbound invokes DeleteOutbound on a target node.
func ReqDeleteOutbound(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.DeleteOutboundReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to DeleteOutboundReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.DeleteOutbound(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		if sanitized := SanitizeChainURIError(err.Error(), ""); sanitized != err.Error() {
			return nil, fmt.Errorf("%s", sanitized)
		}
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatOutboundRPCErr(rsp.GetCode(), rsp.GetMsg(), "")
	}
	return rsp, nil
}

// ReqListOutbounds invokes ListOutbounds on a target node.
func ReqListOutbounds(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.ListOutboundsReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to ListOutboundsReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.ListOutbounds(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		if sanitized := SanitizeChainURIError(err.Error(), ""); sanitized != err.Error() {
			return nil, fmt.Errorf("%s", sanitized)
		}
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatOutboundRPCErr(rsp.GetCode(), rsp.GetMsg(), "")
	}
	return rsp, nil
}

func formatRoutingRuleRPCErr(code int32, msg string) error {
	clean := SanitizeChainURIError(msg, "")
	if clean == "" {
		clean = fmt.Sprintf("routing rule rpc failed with code %d", code)
	}
	return fmt.Errorf("[code=%d] %s", code, clean)
}

// ReqAddRoutingRule invokes AddRoutingRule on a target node and returns the typed response.
func ReqAddRoutingRule(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.RoutingRuleOpReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to RoutingRuleOpReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.AddRoutingRule(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatRoutingRuleRPCErr(rsp.GetCode(), rsp.GetMsg())
	}
	return rsp, nil
}

// ReqUpdateRoutingRule invokes UpdateRoutingRule on a target node and returns the typed response.
func ReqUpdateRoutingRule(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.RoutingRuleOpReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to RoutingRuleOpReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.UpdateRoutingRule(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatRoutingRuleRPCErr(rsp.GetCode(), rsp.GetMsg())
	}
	return rsp, nil
}

// ReqDeleteRoutingRule invokes DeleteRoutingRule on a target node and returns the typed response.
func ReqDeleteRoutingRule(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.DeleteRoutingRuleReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to DeleteRoutingRuleReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.DeleteRoutingRule(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatRoutingRuleRPCErr(rsp.GetCode(), rsp.GetMsg())
	}
	return rsp, nil
}

// ReqListRoutingRules invokes ListRoutingRules on a target node and returns the typed response.
func ReqListRoutingRules(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.ListRoutingRulesReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to ListRoutingRulesReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.ListRoutingRules(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatRoutingRuleRPCErr(rsp.GetCode(), rsp.GetMsg())
	}
	return rsp, nil
}

// ReqRefreshRoutingRules invokes RefreshRoutingRules on a target node and returns the typed response.
func ReqRefreshRoutingRules(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.RefreshRoutingRulesReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to RefreshRoutingRulesReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.RefreshRoutingRules(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatRoutingRuleRPCErr(rsp.GetCode(), rsp.GetMsg())
	}
	return rsp, nil
}

func formatBandwidthRPCErr(code int32, msg string) error {
	if msg == "" {
		msg = fmt.Sprintf("bandwidth rpc failed with code %d", code)
	}
	return fmt.Errorf("[code=%d] %s", code, msg)
}

// ReqGetNodeBandwidth invokes GetNodeBandwidth on a target node and returns the typed response.
func ReqGetNodeBandwidth(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.GetNodeBandwidthReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to GetNodeBandwidthReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.GetNodeBandwidth(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatBandwidthRPCErr(rsp.GetCode(), rsp.GetMsg())
	}
	return rsp, nil
}

// ReqSetNodeBandwidth invokes SetNodeBandwidth on a target node and returns the typed response.
func ReqSetNodeBandwidth(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.SetNodeBandwidthReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to SetNodeBandwidthReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.SetNodeBandwidth(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatBandwidthRPCErr(rsp.GetCode(), rsp.GetMsg())
	}
	return rsp, nil
}

// ReqSetInboundBandwidth invokes SetInboundBandwidth on a target node and returns the typed response.
func ReqSetInboundBandwidth(ctx context.Context, reqData []byte, endNodeAccessClient proto.EndNodeAccessClient, nodeAuthInfo *proto.NodeAuthInfo, token string) (interface{}, error) {
	req := &proto.SetInboundBandwidthReq{}
	if err := pb.Unmarshal(reqData, req); err != nil {
		return nil, fmt.Errorf("can't unmarshal req to SetInboundBandwidthReq > %v", err)
	}
	req.NodeAuthInfo = nodeAuthInfo
	rsp, err := endNodeAccessClient.SetInboundBandwidth(ctx, req, grpc.ForceCodec(rpc.NewEncryptMessageCodec(token)))
	if err != nil {
		return nil, err
	}
	if rsp.GetCode() != 0 {
		return nil, formatBandwidthRPCErr(rsp.GetCode(), rsp.GetMsg())
	}
	return rsp, nil
}

// SanitizeChainURIError redacts any proxy URI credentials or sensitive query
// parameters from an error message so outbound URIs and auth tokens never leak
// into logs or API responses.
func SanitizeChainURIError(msg, rawURI string) string {
	if msg == "" {
		return msg
	}
	out := msg
	trimmedURI := strings.TrimSpace(rawURI)
	if trimmedURI != "" {
		out = strings.ReplaceAll(out, trimmedURI, chain.RedactURI(trimmedURI))
		if u, err := url.Parse(trimmedURI); err == nil {
			if u.User != nil {
				if user := u.User.Username(); user != "" {
					out = strings.ReplaceAll(out, user, "[REDACTED]")
				}
				if pass, ok := u.User.Password(); ok && pass != "" {
					out = strings.ReplaceAll(out, pass, "[REDACTED]")
				}
			}
			redactPluginOpts := func(pluginVal string) {
				for _, part := range strings.Split(pluginVal, ";") {
					k, v, ok := strings.Cut(part, "=")
					if !ok || v == "" {
						continue
					}
					switch strings.ToLower(strings.TrimSpace(k)) {
					case "password", "passwd", "psk", "auth", "token", "obfs-password":
						out = strings.ReplaceAll(out, v, "[REDACTED]")
					}
				}
			}
			// Split RawQuery on '&' directly because url.URL.Query() drops parameters
			// when raw SIP003 plugin values contain unescaped semicolons (Go 1.17+).
			for _, pair := range strings.Split(u.RawQuery, "&") {
				if pair == "" {
					continue
				}
				rawKey, rawVal, ok := strings.Cut(pair, "=")
				if !ok || rawVal == "" {
					continue
				}
				k := strings.ToLower(strings.TrimSpace(rawKey))
				if unescKey, err := url.QueryUnescape(rawKey); err == nil {
					k = strings.ToLower(strings.TrimSpace(unescKey))
				}
				v := rawVal
				if unescVal, err := url.QueryUnescape(rawVal); err == nil {
					v = unescVal
				}
				switch k {
				case "obfs-password", "psk", "password", "passwd", "auth", "token":
					out = strings.ReplaceAll(out, v, "[REDACTED]")
					out = strings.ReplaceAll(out, rawVal, "[REDACTED]")
				case "plugin":
					redactPluginOpts(v)
					if rawVal != v {
						redactPluginOpts(rawVal)
					}
				}
			}
			if strings.EqualFold(u.Scheme, "vmess") && u.Host != "" {
				out = strings.ReplaceAll(out, u.Host, "[REDACTED]")
			}
		}
		if spec, err := chain.ParseURI(trimmedURI); err == nil && spec != nil {
			for _, secret := range []string{
				spec.Password,
				spec.UUID,
				spec.Username,
				spec.ObfsPassword,
				spec.RealityPublicKey,
				spec.RealityShortID,
			} {
				if secret != "" {
					out = strings.ReplaceAll(out, secret, "[REDACTED]")
				}
			}
			for k, v := range spec.PluginOpts {
				if v == "" {
					continue
				}
				switch strings.ToLower(strings.TrimSpace(k)) {
				case "password", "passwd", "psk", "auth", "token", "obfs-password":
					out = strings.ReplaceAll(out, v, "[REDACTED]")
				}
			}
		}
	}
	// Also redact any embedded proxy URIs if rawURI was omitted or paraphrased.
	for _, field := range strings.Fields(out) {
		cand := strings.Trim(field, "\"'()[]{},;")
		idx := strings.Index(cand, "://")
		if idx <= 0 {
			continue
		}
		scheme := strings.ToLower(cand[:idx])
		if strings.ContainsRune(cand, '@') ||
			scheme == "vmess" || scheme == "snell" || scheme == "ss" ||
			strings.Contains(cand, "psk=") || strings.Contains(cand, "password=") ||
			strings.Contains(cand, "passwd=") ||
			strings.Contains(cand, "auth=") || strings.Contains(cand, "obfs-password=") {
			if redacted := chain.RedactURI(cand); redacted != "" && redacted != cand {
				out = strings.ReplaceAll(out, cand, redacted)
			}
		}
	}
	return out
}
