package common

const (
	Login       = "api/login"
	ListNodeURI = "api/node"
	ListCert    = "api/getCerts"
	Containers  = "api/containers"

	Gateway   = "api/gateway"
	PingCheck = "api/pingCheck"
	ApplyCert = "api/cert"

	FastAddInbound = "api/inbound/fast"
	Inbound        = "api/inbound"
	Inbounds       = "api/inbounds"
	InboundsGroups = "api/inbounds/groups"

	CopyUserBetweenNodes = "api/copyUserBetweenNodes"
	User                 = "api/user"
	UserReset            = "api/user/reset"

	Update = "api/update"

	RotateInboundPort = "api/rotateInboundPort"
	RotateAllPorts    = "api/rotateAllPorts"

	UserRole        = "api/user" // used as base path for /api/user/:name/role
	UserBandwidth   = "api/user" // used as base path for /api/user/:name/bandwidth
	UserClientLimit = "api/user" // used as base path for /api/user/:name/client-limit

	Logout         = "api/logout"
	ChangePassword = "api/profile/password"
	Status         = "api/status"
	TransferCert   = "api/cert/transfer"
)
