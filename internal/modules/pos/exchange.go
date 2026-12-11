package pos

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/acct"
	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// Exchanges (docs/10 §5, ADR-0020): return lines and new sale lines in one cart and one
// transaction, settled net.
//
//	return     Dr Sales Returns / Cr POS clearing (the credit; a customer's open invoice is reduced first)
//	new sale   Dr POS clearing (tender "exchange", up to the credit) + other tenders / Cr Sales
//	the rest   Dr POS clearing / Cr Cash (paid out) or Cr Stored value (a store-credit voucher)
//
// POS clearing is back to zero once the exchange is posted. The return and the sale are ordinary
// documents (a sales return and a POS receipt) linked by pos.exchanges and core.document_links.

const (
	SrcExchange         = "pos.exchange"
	EventExchangePosted = "pos.exchange.posted"
)

// ExchangeInput is a return and a new sale in one cart.
type ExchangeInput struct {
	ShiftID uuid.UUID `json:"shift_id"`
	// Return is what comes back: against a receipt (receipt_no or invoice_id, with lines) or without
	// one (no_receipt with items). Its shift_id and refund_method are ignored.
	Return ReturnInput `json:"return"`
	// Sale is the new cart; its tenders pay what the return's credit does not cover. Its shift_id is
	// ignored. Without lines everything is paid out.
	Sale SaleInput `json:"sale"`
	// RefundMethod is how credit beyond the new sale is paid out: cash (default) or store_credit.
	RefundMethod string `json:"refund_method"`
}

// ExchangeResult is the posted exchange.
type ExchangeResult struct {
	ID      uuid.UUID    `json:"id"`
	ShiftID uuid.UUID    `json:"shift_id"`
	Return  ReturnResult `json:"return"`
	Sale    *SaleResult  `json:"sale"`
	// Credit is what the return gave back to the cart (beyond what reduced a customer's open
	// invoice); Applied the part used on the new sale; Refunded the rest, paid out.
	Credit       dec.Decimal `json:"credit"`
	Applied      dec.Decimal `json:"applied"`
	Refunded     dec.Decimal `json:"refunded"`
	RefundMethod string      `json:"refund_method,omitempty"`
	// NetDue is the new sale less the credit: above zero the customer paid it, below zero it was
	// paid out.
	NetDue  dec.Decimal      `json:"net_due"`
	Voucher *StoredValueCard `json:"voucher,omitempty"`
}

// Exchange posts a return and a new sale in one transaction and settles the difference.
func (s *Service) Exchange(ctx context.Context, in ExchangeInput) (ExchangeResult, error) {
	var out ExchangeResult
	refundMethod := in.RefundMethod
	if refundMethod == "" {
		refundMethod = "cash"
	}
	if refundMethod != "cash" && refundMethod != sales.RefundStoreCredit {
		return out, apperr.Validation("bad_refund_method", "the rest of an exchange is paid out in cash or as store credit")
	}
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		id, err := who(ctx)
		if err != nil {
			return err
		}
		sh, err := lockShift(ctx, tx, id.CompanyID, in.ShiftID, "FOR SHARE")
		if err != nil {
			return err
		}
		if err := requireOpen(sh); err != nil {
			return err
		}
		exID := ids.New()
		retIn := in.Return
		retIn.ShiftID, retIn.RefundMethod = sh.ID, sales.RefundExchange
		ret, err := s.returnTx(ctx, tx, retIn, exID)
		if err != nil {
			return err
		}
		out = ExchangeResult{ID: exID, ShiftID: sh.ID, Return: ret, Credit: ret.Refunded, Applied: dec.Zero, Refunded: dec.Zero}

		saleTotal := dec.Zero
		var invoiceID uuid.UUID
		if len(in.Sale.Lines) > 0 {
			saleIn := in.Sale
			saleIn.ShiftID = sh.ID
			if saleIn.CustomerID == uuid.Nil && in.Return.CustomerID != uuid.Nil {
				saleIn.CustomerID = in.Return.CustomerID
			}
			if out.Credit.IsPositive() {
				// Price the new cart in a savepoint (paid in exact cash) to learn its total.
				sp, err := tx.Begin(ctx)
				if err != nil {
					return err
				}
				probeIn := saleIn
				probeIn.Tenders = []sales.Tender{{Method: "cash"}}
				probe, err := s.sellTx(ctx, sp, probeIn, sellOpts{exchange: true})
				if rbErr := sp.Rollback(ctx); rbErr != nil && err == nil {
					err = rbErr
				}
				if err != nil {
					return err
				}
				out.Applied = dec.Money(probe.Total)
				if out.Applied.GreaterThan(out.Credit) {
					out.Applied = out.Credit
				}
				if out.Applied.IsPositive() {
					saleIn.Tenders = append([]sales.Tender{{Method: sales.RefundExchange, Amount: out.Applied}}, saleIn.Tenders...)
				}
			}
			sale, err := s.sellTx(ctx, tx, saleIn, sellOpts{exchange: true})
			if err != nil {
				return err
			}
			out.Sale = &sale
			saleTotal, invoiceID = sale.Total, sale.ID
			if _, err := tx.Exec(ctx, `
				INSERT INTO core.document_links (id, tenant_id, company_id, from_type, from_id, to_type, to_id, relation)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 'exchange')`,
				ids.New(), id.TenantID, id.CompanyID, sales.SrcReturn, ret.ID, sales.SrcInvoice, sale.ID); err != nil {
				return err
			}
		}

		// The credit the new sale did not use is paid out.
		var journalID uuid.UUID
		rest := out.Credit.Sub(out.Applied)
		if rest.IsPositive() {
			out.Refunded, out.RefundMethod = rest, refundMethod
			credit := acct.RoleStoredValue
			if refundMethod == "cash" {
				rep, err := report(ctx, tx, sh, "x")
				if err != nil {
					return err
				}
				if rest.GreaterThan(rep.ExpectedCash) {
					return apperr.Conflict("insufficient_cash", "the drawer should hold %s; %s cannot be paid out", rep.ExpectedCash.StringFixed(2), rest.StringFixed(2))
				}
				credit = acct.RoleCash
			}
			if journalID, err = acct.Post(ctx, tx, acct.Journal{
				CompanyID: id.CompanyID, Date: sh.BusinessDate, SourceType: SrcExchange, SourceID: exID, Memo: "Exchange: rest of return " + ret.DocNo,
				Lines: []acct.Line{acct.Dr(acct.RolePOSClearing, rest), acct.Cr(credit, rest)},
			}); err != nil {
				return err
			}
			if refundMethod == sales.RefundStoreCredit {
				customer := in.Sale.CustomerID
				if customer == uuid.Nil {
					customer = in.Return.CustomerID
				}
				v, err := issueCard(ctx, tx, ids.New(), cardIssue{kind: TenderStoreCredit, customerID: customer, amount: rest, shiftID: sh.ID,
					sourceType: SrcExchange, sourceID: exID, journalID: journalID})
				if err != nil {
					return err
				}
				out.Voucher = &v
			}
		}
		out.NetDue = saleTotal.Sub(out.Credit)
		if _, err := tx.Exec(ctx, `
			INSERT INTO pos.exchanges (id, tenant_id, company_id, shift_id, return_id, invoice_id, credit, applied, refunded, refund_method, net_due, journal_id, created_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
			exID, id.TenantID, id.CompanyID, sh.ID, ret.ID, nullUUID(invoiceID), out.Credit, out.Applied, out.Refunded, nullStr(out.RefundMethod),
			out.NetDue, nullUUID(journalID), nullUUID(id.UserID)); err != nil {
			return err
		}
		return record(ctx, tx, SrcExchange, exID, audit.ActionPost, EventExchangePosted, map[string]any{
			"exchange_id": exID, "shift_id": sh.ID, "return_id": ret.ID, "invoice_id": nullUUID(invoiceID), "credit": out.Credit.String(),
			"applied": out.Applied.String(), "refunded": out.Refunded.String(), "net_due": out.NetDue.String(),
		})
	})
	return out, err
}
