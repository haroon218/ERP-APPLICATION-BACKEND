package server

import "github.com/erp/erp/internal/platform/httpx"

// businessModules lists the route sets of the business modules, mounted under /api/v1 behind
// authentication and idempotency. To plug a module in, append its Mount function here, for example:
//
//	invhttp.Mount,   // internal/modules/inventory/adapters/http
//	accthttp.Mount,  // internal/modules/acct/adapters/http
//
// The core module (companies, users, roles, audit) is wired in server.go because it also needs the
// auth service and the platform token.
var businessModules = []httpx.Module{}
