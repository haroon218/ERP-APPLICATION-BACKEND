package acct

// Permissions checked by the accounting API. Every name is in the catalog of
// internal/modules/core/permissions.go (resource × standard action, or a special permission).
const (
	PermAccountView   = "acct.account.view"
	PermAccountCreate = "acct.account.create"
	PermAccountEdit   = "acct.account.edit"

	PermJournalView       = "acct.journal.view"
	PermJournalPostManual = "acct.journal.post_manual"
	PermJournalReverse    = "acct.journal.reverse"

	PermReceiptView   = "acct.receipt.view"
	PermReceiptCreate = "acct.receipt.create"

	PermPaymentView     = "acct.payment.view"
	PermPaymentCreate   = "acct.payment.create"
	PermPaymentAllocate = "acct.payment.allocate"

	PermExpenseView   = "acct.expense.view"
	PermExpenseCreate = "acct.expense.create"
	PermExpenseCancel = "acct.expense.cancel"

	PermBankAccountView   = "acct.bank_account.view"
	PermBankAccountCreate = "acct.bank_account.create"
	PermBankAccountEdit   = "acct.bank_account.edit"

	// Cheques: create records a received or drafted cheque; post deposits, issues and clears it;
	// cancel bounces or stops it (each of those posts a counter-entry).
	PermChequeView   = "acct.cheque.view"
	PermChequeCreate = "acct.cheque.create"
	PermChequePost   = "acct.cheque.post"
	PermChequeCancel = "acct.cheque.cancel"

	// Bank reconciliation: create imports a statement, edit matches and unmatches lines, post
	// creates a journal from a statement line (bank charges, profit, transfers).
	PermBankRecView   = "acct.bank_reconciliation.view"
	PermBankRecCreate = "acct.bank_reconciliation.create"
	PermBankRecEdit   = "acct.bank_reconciliation.edit"
	PermBankRecPost   = "acct.bank_reconciliation.post"

	// PermYearClose closes a fiscal year into Retained Earnings and reopens it.
	PermYearClose = "acct.year.close"

	// PermReportsView opens the financial statements (trial balance, P&L, balance sheet, GL,
	// cash book, aging).
	PermReportsView = "reports.acct.view"
	// PermCreditReportsView also opens customer ledgers and AR aging.
	PermCreditReportsView = "reports.credit.view"
)

// Event types emitted by the accounting API (doc 16 naming).
const (
	EventJournalPosted   = "acct.journal.posted"
	EventJournalReversed = "acct.journal.reversed"
	EventPaymentPosted   = "acct.payment.posted"
	EventExpensePosted   = "acct.expense.posted"
	EventAccountChanged  = "acct.account.changed"

	EventAccountRoleChanged = "acct.account_role.changed"
	EventYearClosed         = "acct.year.closed"
	EventYearReopened       = "acct.year.reopened"
	EventChequeChanged      = "acct.cheque.changed"
	EventStatementImported  = "acct.bank_statement.imported"
	EventStatementMatched   = "acct.bank_statement.matched"
)
