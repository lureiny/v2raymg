package common

const (
	Login       = "api/login"
	ListNodeURI = "api/node"
	ListCert    = "api/getCerts"
	Containers  = "api/containers"

	PingCheck = "api/pingCheck"
	ApplyCert = "api/cert"

	FastAddInbound      = "api/inbound/fast"
	Inbound             = "api/inbound"
	Inbounds            = "api/inbounds"
	InboundsGroups      = "api/inbounds/groups"
	Outbounds           = "api/outbounds"
	RoutingRules        = "api/routing/rules"
	RefreshRoutingRules = "api/routing/rules/refresh"

	User           = "api/user"
	UserReset      = "api/user/reset"
	Profile        = "api/profile"
	ChangePassword = "api/profile/password"

	Update = "api/update"

	RotateInboundPort = "api/rotateInboundPort"
	RotateAllPorts    = "api/rotateAllPorts"

	UserRole        = "api/user" // used as base path for /api/user/:name/role
	UserBandwidth   = "api/user" // used as base path for /api/user/:name/bandwidth
	UserClientLimit = "api/user" // used as base path for /api/user/:name/client-limit

	Logout       = "api/logout"
	Status       = "api/status"
	TransferCert = "api/cert/transfer"
)
