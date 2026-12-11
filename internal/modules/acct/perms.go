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

	PermBankAccountView = "acct.bank_account.view"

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
)
