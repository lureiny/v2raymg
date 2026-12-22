package client

type ReqToEndNodeType int

const (
	AddUsersReqType ReqToEndNodeType = iota
	DeleteUsersReqType
	UpdateUsersReqType
	ResetUserReqType
	GetSubReqType
	GetBandWidthStatsReqType
	AddInboundReqType
	GetUsersReqType
	GetInboundReqType
	UpdateProxyReqType
	ObtainNewCertType
	FastAddInboundType
	TransferCertType
	GetCertsType
	GetPingMetricType
	RegisterNodeType
	HeartBeatType
	SetPingCheckType
	GetNodeMetricType
	ListInboundReqType
	DeleteInboundByNameReqType
	GetNodeGroupsReqType
	SetNodeGroupsReqType
	UpsertClusterUsersReqType
	GetStatusReqType
	GetProfileReqType
	DeleteCertReqType
	RotateInboundPortReqType
	RotateAllPortsReqType
	ResetAuthTokenReqType
	GetContainersReqType
	SetContainerEnabledReqType
	ResetUserTrafficReqType
	SetInboundGroupsReqType
	ProvisionChainRelayReqType
	RevokeChainRelayReqType
	AddOutboundReqType
	UpdateOutboundReqType
	DeleteOutboundReqType
	ListOutboundsReqType
	AddRoutingRuleReqType
	UpdateRoutingRuleReqType
	DeleteRoutingRuleReqType
	ListRoutingRulesReqType
	RefreshRoutingRulesReqType
)
