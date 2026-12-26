package pos

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/erp/erp/internal/modules/sales"
	"github.com/erp/erp/internal/platform/audit"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
	"github.com/erp/erp/internal/shared/dec"
	"github.com/erp/erp/internal/shared/ids"
)

// PermReturnNoReceipt takes goods back at the register without a receipt (docs/10 §5).
const PermReturnNoReceipt = "pos.return.no_receipt"

// ReturnLine is part of a receipt line coming back. Give the line by id or by its number on the
// receipt. Qty is in the item's base unit.
type ReturnLine struct {
	InvoiceLineID uuid.UUID   `json:"invoice_line_id"`
	LineNo        int         `json:"line_no"`
	Qty           dec.Decimal `json:"qty"`
	Serials       []string    `json:"serials,omitempty"` // the serial / IMEI units coming back
}

// ReturnInput is a return at the counter, against a receipt or without one.
type ReturnInput struct {
	ShiftID   uuid.UUID    `json:"shift_id"`
	ReceiptNo string       `json:"receipt_no"` // the receipt's doc_no, as printed
	InvoiceID uuid.UUID    `json:"invoice_id"`
	Lines     []ReturnLine `json:"lines"`
	// NoReceipt takes goods back without a receipt. It needs pos.return.no_receipt, or a
	// supervisor's token for it (action pos.return.no_receipt, no document, amount the return's
	// total), and a reason. Items replace Lines: each comes back at the item's current average cost
	// and is refunded at its given price or today's selling price. The return is listed in the
	// void/discount audit.
	NoReceipt  bool                        `json:"no_receipt"`
	Items      []sales.NoInvoiceReturnLine `json:"items"`
	CustomerID uuid.UUID                   `json:"customer_id"` // a no-receipt return to a named customer
	// RefundMethod: walk-in returns are refunded in cash by default; a customer's credit stays on the
	// account unless "cash", "bank" or "store_credit" is chosen. "store_credit" issues a voucher for
	// the refund, redeemable as a tender.
	RefundMethod string `json:"refund_method"`
	ToState      string `json:"to_state"`
	Reason       string `json:"reason"`
	// OverrideToken is a supervisor's approval for a cashier without pos.return.create (or
	// pos.return.no_receipt): action, document the receipt's invoice id (none without a receipt),
	// amount the return's total. Without it the return fails with 403 override_required and fields
	// saying what to ask for.
	OverrideToken string `json:"override_token"`

	unpaidDelivery bool // the rider never collected the cash
}

// ReturnResult is the posted return and how it was settled.
type ReturnResult struct {
	sales.ReturnResult
	ShiftID      uuid.UUID  `json:"shift_id"`
	InvoiceID    uuid.UUID  `json:"invoice_id"`
	RefundMethod string     `json:"refund_method"`
	ApprovedBy   *uuid.UUID `json:"approved_by,omitempty"`
	NoReceipt    bool       `json:"no_receipt,omitempty"`
	// Voucher is the store-credit voucher issued for a refund to store credit.
	Voucher *StoredValueCard `json:"voucher,omitempty"`
}

// Return takes goods back in an open shift. Against a receipt, stock comes back at the cost it was
// sold at; without one, at the item's current cost. A cash refund comes out of the drawer, so it
// cannot exceed the cash expected in it. Approvals that depend on the return's total are checked
// once it is computed, in the same transaction.
func (s *Service) Return(ctx context.Context, in ReturnInput) (ReturnResult, error) {
	var out ReturnResult
	err := tenancy.WithTx(ctx, s.Pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = s.returnTx(ctx, tx, in, uuid.Nil)
		return err
	})
	return out, err
}

// returnTx posts a return inside tx. exchangeID is set when the return is half of an exchange: the
// refund method is then "exchange" (the credit pays for the new sale through POS clearing).
func (s *Service) returnTx(ctx context.Context, tx pgx.Tx, in ReturnInput, exchangeID uuid.UUID) (ReturnResult, error) {
	var out ReturnResult
	id, err := who(ctx)
	if err != nil {
		return out, err
	}
	method := in.RefundMethod
	switch method {
	case "", "credit_account", "cash", "bank", sales.RefundStoreCredit:
	case sales.RefundExchange:
		if exchangeID == uuid.Nil {
			return out, apperr.Validation("bad_refund_method", "an exchange is taken through /pos/exchanges")
		}
	default:
		return out, apperr.Validation("bad_refund_method", "refund by cash, bank, store credit or on the customer's account")
	}
	if in.NoReceipt {
		if len(in.Items) == 0 {
			return out, apperr.Validation("no_lines", "add at least one item to return")
		}
		if in.Reason == "" {
			return out, apperr.Validation("reason_required", "say why goods are taken back without a receipt")
		}
	} else if len(in.Lines) == 0 {
		return out, apperr.Validation("no_lines", "choose at least one line to return")
	}
	sh, err := lockShift(ctx, tx, id.CompanyID, in.ShiftID, "FOR SHARE")
	if err != nil {
		return out, err
	}
	if err := requireOpen(sh); err != nil {
		return out, err
	}
	rep, err := report(ctx, tx, sh, "x")
	if err != nil {
		return out, err
	}

	var res sales.ReturnResult
	var invoiceID uuid.UUID
	customerID := in.CustomerID
	var receiptTotal dec.Decimal
	var approval *auth.Override
	if in.NoReceipt {
		if method == "" {
			method = "cash"
			if customerID != uuid.Nil {
				method = "credit_account"
			}
		}
		smethod := method
		if method == "credit_account" {
			smethod = "credit_note"
		}
		var warehouseID uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT warehouse_id FROM pos.terminals WHERE id = $1`, sh.TerminalID).Scan(&warehouseID); err != nil {
			return out, err
		}
		// The register's own permission (or a supervisor's token, below) stands in for the sales
		// module's manager permission.
		nr, err := s.Sales.CreateReturnWithoutInvoice(withPerms(ctx, sales.PermReturnWithoutInvoice), sales.NoInvoiceReturnInput{
			CompanyID: id.CompanyID, CustomerID: customerID, WarehouseID: warehouseID, Date: sh.BusinessDate, Lines: in.Items,
			RefundMethod: smethod, ToState: in.ToState, Reason: in.Reason,
		})
		if err != nil {
			return out, err
		}
		res = nr.ReturnResult
		if approval, err = checkOrOverride(ctx, tx, PermReturnNoReceipt, in.OverrideToken, uuid.Nil, res.Total,
			"override_required", "a return without a receipt needs a supervisor's approval"); err != nil {
			return out, err
		}
	} else {
		invoiceID = in.InvoiceID
		if invoiceID == uuid.Nil {
			if in.ReceiptNo == "" {
				return out, apperr.Validation("receipt_required", "scan the receipt or type its number")
			}
			err := tx.QueryRow(ctx, `SELECT id FROM sales.invoice_keys WHERE company_id = $1 AND doc_no = $2`, id.CompanyID, in.ReceiptNo).Scan(&invoiceID)
			if err == pgx.ErrNoRows {
				return out, apperr.NotFound("receipt " + in.ReceiptNo)
			}
			if err != nil {
				return out, err
			}
		}
		// The key registry gives the invoice date, so one monthly partition is read (ADR-0010).
		var docDate time.Time
		var cust *uuid.UUID
		err = tx.QueryRow(ctx, `
			SELECT i.doc_date, i.customer_id, i.total FROM sales.invoices i
			WHERE i.id = $1 AND i.company_id = $2 AND i.doc_date = (SELECT k.doc_date FROM sales.invoice_keys k WHERE k.id = $1)`,
			invoiceID, id.CompanyID).Scan(&docDate, &cust, &receiptTotal)
		if err == pgx.ErrNoRows {
			return out, apperr.NotFound("receipt")
		}
		if err != nil {
			return out, err
		}
		customerID = deref(cust)
		lines := make([]sales.ReturnLine, len(in.Lines))
		for i, l := range in.Lines {
			lineID := l.InvoiceLineID
			if lineID == uuid.Nil {
				err := tx.QueryRow(ctx, `SELECT id FROM sales.invoice_lines WHERE invoice_id = $1 AND doc_date = $2 AND line_no = $3`,
					invoiceID, docDate, l.LineNo).Scan(&lineID)
				if err == pgx.ErrNoRows {
					return out, apperr.Validation("line_not_found", "line %d is not on this receipt", l.LineNo)
				}
				if err != nil {
					return out, err
				}
			}
			lines[i] = sales.ReturnLine{InvoiceLineID: lineID, Qty: l.Qty, Serials: l.Serials}
		}
		if method == "" && customerID == uuid.Nil {
			method = "cash"
		}
		ri := sales.ReturnInput{
			CompanyID: id.CompanyID, InvoiceID: invoiceID, Date: sh.BusinessDate, Lines: lines, RefundMethod: method, ToState: in.ToState, Reason: in.Reason,
		}
		if in.unpaidDelivery {
			method, ri = sales.RefundCOD, ri.UnpaidDelivery()
		}
		if res, err = s.Sales.CreateReturn(ctx, ri); err != nil {
			return out, err
		}
		if approval, err = checkOrOverride(ctx, tx, PermReturnCreate, in.OverrideToken, invoiceID, res.Total,
			"override_required", "a return needs a supervisor's approval"); err != nil {
			return out, err
		}
		// Points the receipt earned go back with the share of it that came back.
		if receiptTotal.IsPositive() {
			if err := reverseLoyalty(ctx, tx, sh, invoiceID, dec.Div(res.Total, receiptTotal), false, sh.BusinessDate, sales.SrcReturn, res.ID); err != nil {
				return out, err
			}
		}
	}
	var approvedBy, overrideID *uuid.UUID
	if approval != nil {
		approvedBy, overrideID = &approval.SupervisorID, &approval.ID
	}
	if !res.Refunded.IsPositive() {
		method = "credit_account"
	} else if method == "" || method == "credit_account" {
		method = "cash"
	}
	if method == "cash" && res.Refunded.GreaterThan(rep.ExpectedCash) {
		return out, apperr.Conflict("insufficient_cash", "the drawer should hold %s; a cash refund of %s is not possible", rep.ExpectedCash.StringFixed(2), res.Refunded.StringFixed(2))
	}
	out = ReturnResult{ReturnResult: res, ShiftID: sh.ID, InvoiceID: invoiceID, RefundMethod: method, ApprovedBy: approvedBy, NoReceipt: in.NoReceipt}
	// A refund to store credit is a voucher (Cr Stored value was posted by the return).
	if method == sales.RefundStoreCredit {
		v, err := issueCard(ctx, tx, ids.New(), cardIssue{kind: TenderStoreCredit, customerID: customerID, amount: res.Refunded, shiftID: sh.ID,
			sourceType: sales.SrcReturn, sourceID: res.ID, journalID: res.JournalID})
		if err != nil {
			return out, err
		}
		out.Voucher = &v
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO pos.shift_returns (return_id, tenant_id, company_id, shift_id, invoice_id, refund_method, total, refunded, approved_by, override_id,
			no_receipt, exchange_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		res.ID, id.TenantID, id.CompanyID, sh.ID, nullUUID(invoiceID), method, res.Total, res.Refunded, approvedBy, overrideID,
		in.NoReceipt, nullUUID(exchangeID)); err != nil {
		return out, err
	}
	payload := map[string]any{
		"return_id": res.ID, "shift_id": sh.ID, "invoice_id": nullUUID(invoiceID), "refund_method": method, "refunded": res.Refunded.String(),
		"approved_by": approvedBy, "no_receipt": in.NoReceipt,
	}
	return out, record(ctx, tx, SrcShift, sh.ID, audit.ActionPost, EventReturnTaken, payload)
}
