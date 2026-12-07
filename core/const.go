package core

import "time"

const (
	AppName    = "cerberus"
	VarIPBlock = "cerberus-block"
	VarReqID   = "cerberus-request-id"
	VarReason  = "cerberus-reason"
	Version    = "v0.5.0"
	NonceTTL   = 2 * time.Minute
)
