package server

import (
	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/modules/inventory"
	"github.com/erp/erp/internal/modules/mfg"
	"github.com/erp/erp/internal/modules/purchase"
	"github.com/erp/erp/internal/platform/httpx"
)

// businessModules lists the route sets of the business modules, mounted under /api/v1 behind
// authentication and idempotency. To plug a module in, append its Mount function here.
//
// The core module (companies, users, roles, audit) is wired in server.go because it also needs the
// auth service and the platform token.
var businessModules = []httpx.Module{
	purchase.Mount,
	mfg.Mount,
}

// Every new company gets the default chart of accounts and the default units, reason codes and
// category, inside the company-creation transaction.
func init() {
	core.RegisterCompanySeeder("acct", acct.SeedCompany)
	core.RegisterCompanySeeder("inventory", inventory.SeedCompany)
}
