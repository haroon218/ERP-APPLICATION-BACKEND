package templates

import "strings"

// Label dictionaries for {{t "key"}}. A template's locale picks the dictionary; a key missing from
// it falls back to English, and a key missing from English prints as the key itself.

var labelsEN = map[string]string{
	"receipt": "Receipt", "invoice": "Invoice", "tax_invoice": "Tax Invoice", "quotation": "Quotation",
	"sales_order": "Sales Order", "delivery_note": "Delivery Note", "credit_note": "Credit Note",
	"purchase_order": "Purchase Order", "grn": "Goods Received Note", "purchase_return": "Purchase Return",
	"payment_receipt": "Payment Receipt", "payment_voucher": "Payment Voucher", "statement": "Statement of Account",
	"payslip": "Payslip", "pick_list": "Pick List", "vendor_bill": "Purchase Invoice", "sales_receipt": "Sales Receipt",
	"no": "No.", "doc_no": "Number", "date": "Date", "due_date": "Due date", "valid_until": "Valid until", "reference": "Reference",
	"customer": "Customer", "vendor": "Supplier", "bill_to": "Bill to", "ship_to": "Ship to", "phone": "Phone", "address": "Address",
	"tax_id": "Tax ID", "cashier": "Cashier", "salesperson": "Salesperson", "register": "Till", "shift": "Shift",
	"item": "Item", "code": "Code", "description": "Description", "qty": "Qty", "unit": "Unit", "price": "Price", "rate": "Rate",
	"discount": "Discount", "tax": "Tax", "amount": "Amount", "lot": "Lot", "serial": "Serial", "expiry": "Expiry", "weight": "Weight",
	"subtotal": "Subtotal", "rounding": "Rounding", "total": "Total", "total_qty": "Total quantity", "items": "Items",
	"paid": "Paid", "change": "Change", "balance_due": "Balance due", "on_credit": "On credit",
	"previous_balance": "Previous balance", "new_balance": "New balance", "credit_limit": "Credit limit",
	"payment": "Payment", "method": "Method", "payments": "Payments", "installments": "Installments",
	"amount_in_words": "Amount in words", "received_from": "Received from", "paid_to": "Paid to", "received_by": "Received by",
	"applied_to": "Applied to", "unallocated": "Unallocated", "balance_before": "Balance before", "balance_after": "Balance after",
	"period": "Period", "opening_balance": "Opening balance", "closing_balance": "Closing balance", "debit": "Debit", "credit": "Credit",
	"balance": "Balance", "aging": "Aging", "not_due": "Not due", "d1_30": "1–30 days", "d31_60": "31–60 days", "d61_90": "61–90 days",
	"d90_plus": "Over 90 days",
	"employee": "Employee", "employee_no": "Employee no.", "department": "Department", "designation": "Designation", "bank": "Bank account",
	"attendance": "Attendance", "present": "Present", "absent": "Absent", "leave": "Leave", "ot_hours": "Overtime hours",
	"earnings": "Earnings", "deductions": "Deductions", "gross": "Gross pay", "total_deductions": "Total deductions", "net_pay": "Net pay",
	"ytd": "Year to date", "paid_on": "Paid on",
	"bin": "Bin", "picker": "Picker", "warehouse": "Warehouse", "wave": "Wave", "orders": "Orders", "picked": "Picked",
	"notes": "Notes", "terms": "Terms and conditions", "signature": "Authorised signature", "customer_signature": "Customer signature",
	"fiscal_invoice": "Fiscal invoice no.", "scan_to_verify": "Scan to verify", "thank_you": "Thank you!", "page": "Page",
	"printed_at": "Printed", "duplicate": "Duplicate", "vehicle": "Vehicle", "driver": "Driver", "source_doc": "Against",
	"status": "Status", "prepared_by": "Prepared by", "tel": "Tel",
}

var labelsUR = map[string]string{
	"receipt": "رسید", "invoice": "انوائس", "tax_invoice": "ٹیکس انوائس", "quotation": "کوٹیشن",
	"sales_order": "سیلز آرڈر", "delivery_note": "ڈیلیوری نوٹ", "credit_note": "کریڈٹ نوٹ",
	"purchase_order": "خریداری آرڈر", "grn": "مال وصولی نوٹ", "purchase_return": "خریداری واپسی",
	"payment_receipt": "ادائیگی کی رسید", "payment_voucher": "ادائیگی واؤچر", "statement": "کھاتہ",
	"payslip": "تنخواہ سلپ", "pick_list": "پک لسٹ", "vendor_bill": "خریداری انوائس", "sales_receipt": "فروخت کی رسید",
	"no": "نمبر", "doc_no": "نمبر", "date": "تاریخ", "due_date": "ادائیگی کی تاریخ", "valid_until": "میعاد", "reference": "حوالہ",
	"customer": "گاہک", "vendor": "سپلائر", "bill_to": "بنام", "ship_to": "ترسیل کا پتہ", "phone": "فون", "address": "پتہ",
	"tax_id": "ٹیکس نمبر", "cashier": "کیشیئر", "salesperson": "سیلز مین", "register": "کاؤنٹر", "shift": "شفٹ",
	"item": "آئٹم", "code": "کوڈ", "description": "تفصیل", "qty": "مقدار", "unit": "اکائی", "price": "قیمت", "rate": "نرخ",
	"discount": "رعایت", "tax": "ٹیکس", "amount": "رقم", "lot": "لاٹ", "serial": "سیریل", "expiry": "میعاد ختم", "weight": "وزن",
	"subtotal": "ذیلی میزان", "rounding": "راؤنڈنگ", "total": "کل رقم", "total_qty": "کل مقدار", "items": "اشیاء",
	"paid": "ادا شدہ", "change": "بقایا واپسی", "balance_due": "واجب الادا", "on_credit": "ادھار",
	"previous_balance": "سابقہ بقایا", "new_balance": "نیا بقایا", "credit_limit": "ادھار کی حد",
	"payment": "ادائیگی", "method": "طریقہ", "payments": "ادائیگیاں", "installments": "اقساط",
	"amount_in_words": "رقم الفاظ میں", "received_from": "وصول از", "paid_to": "ادا بنام", "received_by": "وصول کنندہ",
	"applied_to": "بل کے عوض", "unallocated": "غیر مختص", "balance_before": "پہلے کا بقایا", "balance_after": "بعد کا بقایا",
	"period": "مدت", "opening_balance": "ابتدائی بقایا", "closing_balance": "اختتامی بقایا", "debit": "نام", "credit": "جمع",
	"balance": "بقایا", "aging": "بقایا کی عمر", "not_due": "ابھی واجب نہیں", "d1_30": "1–30 دن", "d31_60": "31–60 دن", "d61_90": "61–90 دن",
	"d90_plus": "90 دن سے زائد",
	"employee": "ملازم", "employee_no": "ملازم نمبر", "department": "شعبہ", "designation": "عہدہ", "bank": "بینک اکاؤنٹ",
	"attendance": "حاضری", "present": "حاضر", "absent": "غیر حاضر", "leave": "چھٹی", "ot_hours": "اوور ٹائم گھنٹے",
	"earnings": "آمدنی", "deductions": "کٹوتیاں", "gross": "مجموعی تنخواہ", "total_deductions": "کل کٹوتیاں", "net_pay": "قابل ادائیگی تنخواہ",
	"ytd": "سال بھر کا مجموعہ", "paid_on": "ادائیگی کی تاریخ",
	"bin": "خانہ", "picker": "پکر", "warehouse": "گودام", "wave": "ویو", "orders": "آرڈرز", "picked": "اٹھایا گیا",
	"notes": "نوٹ", "terms": "شرائط و ضوابط", "signature": "مجاز دستخط", "customer_signature": "گاہک کے دستخط",
	"fiscal_invoice": "فسکل انوائس نمبر", "scan_to_verify": "تصدیق کے لیے اسکین کریں", "thank_you": "شکریہ!", "page": "صفحہ",
	"printed_at": "پرنٹ", "duplicate": "نقل", "vehicle": "گاڑی", "driver": "ڈرائیور", "source_doc": "بحوالہ",
	"status": "حالت", "prepared_by": "تیار کنندہ", "tel": "فون",
}

var labelsAR = map[string]string{
	"receipt": "إيصال", "invoice": "فاتورة", "tax_invoice": "فاتورة ضريبية", "quotation": "عرض سعر",
	"sales_order": "أمر بيع", "delivery_note": "إشعار تسليم", "credit_note": "إشعار دائن",
	"purchase_order": "أمر شراء", "grn": "إشعار استلام بضاعة", "purchase_return": "مرتجع مشتريات",
	"payment_receipt": "سند قبض", "payment_voucher": "سند صرف", "statement": "كشف حساب",
	"payslip": "قسيمة راتب", "pick_list": "قائمة التجهيز", "vendor_bill": "فاتورة مشتريات", "sales_receipt": "إيصال بيع",
	"no": "رقم", "doc_no": "الرقم", "date": "التاريخ", "due_date": "تاريخ الاستحقاق", "valid_until": "صالح حتى", "reference": "المرجع",
	"customer": "العميل", "vendor": "المورد", "bill_to": "فاتورة إلى", "ship_to": "الشحن إلى", "phone": "الهاتف", "address": "العنوان",
	"tax_id": "الرقم الضريبي", "cashier": "أمين الصندوق", "salesperson": "مندوب المبيعات", "register": "الصندوق", "shift": "الوردية",
	"item": "الصنف", "code": "الرمز", "description": "الوصف", "qty": "الكمية", "unit": "الوحدة", "price": "السعر", "rate": "السعر",
	"discount": "الخصم", "tax": "الضريبة", "amount": "المبلغ", "lot": "التشغيلة", "serial": "الرقم التسلسلي", "expiry": "الانتهاء", "weight": "الوزن",
	"subtotal": "المجموع الفرعي", "rounding": "التقريب", "total": "الإجمالي", "total_qty": "إجمالي الكمية", "items": "الأصناف",
	"paid": "المدفوع", "change": "الباقي", "balance_due": "المبلغ المستحق", "on_credit": "آجل",
	"previous_balance": "الرصيد السابق", "new_balance": "الرصيد الجديد", "credit_limit": "حد الائتمان",
	"payment": "الدفع", "method": "طريقة الدفع", "payments": "المدفوعات", "installments": "الأقساط",
	"amount_in_words": "المبلغ كتابة", "received_from": "استلمنا من", "paid_to": "صرفنا إلى", "received_by": "المستلم",
	"applied_to": "مقابل", "unallocated": "غير مخصص", "balance_before": "الرصيد قبل", "balance_after": "الرصيد بعد",
	"period": "الفترة", "opening_balance": "الرصيد الافتتاحي", "closing_balance": "الرصيد الختامي", "debit": "مدين", "credit": "دائن",
	"balance": "الرصيد", "aging": "أعمار الديون", "not_due": "غير مستحق", "d1_30": "1–30 يوم", "d31_60": "31–60 يوم", "d61_90": "61–90 يوم",
	"d90_plus": "أكثر من 90 يوم",
	"employee": "الموظف", "employee_no": "رقم الموظف", "department": "القسم", "designation": "المسمى الوظيفي", "bank": "الحساب البنكي",
	"attendance": "الحضور", "present": "حضور", "absent": "غياب", "leave": "إجازة", "ot_hours": "ساعات إضافية",
	"earnings": "الاستحقاقات", "deductions": "الاستقطاعات", "gross": "إجمالي الراتب", "total_deductions": "إجمالي الاستقطاعات", "net_pay": "صافي الراتب",
	"ytd": "منذ بداية السنة", "paid_on": "تاريخ الدفع",
	"bin": "الموقع", "picker": "المجهز", "warehouse": "المستودع", "wave": "الموجة", "orders": "الطلبات", "picked": "تم التجهيز",
	"notes": "ملاحظات", "terms": "الشروط والأحكام", "signature": "التوقيع المعتمد", "customer_signature": "توقيع العميل",
	"fiscal_invoice": "رقم الفاتورة الضريبية", "scan_to_verify": "امسح للتحقق", "thank_you": "شكراً لكم!", "page": "صفحة",
	"printed_at": "طُبع", "duplicate": "نسخة", "vehicle": "المركبة", "driver": "السائق", "source_doc": "مقابل",
	"status": "الحالة", "prepared_by": "أعده", "tel": "هاتف",
}

var labelSets = map[string]map[string]string{"en": labelsEN, "ur": labelsUR, "ar": labelsAR}

func langOf(locale string) string {
	lang, _, _ := strings.Cut(strings.ToLower(strings.ReplaceAll(locale, "_", "-")), "-")
	return lang
}

// Label returns the label for key in the language of locale.
func Label(locale, key string) string {
	if set, ok := labelSets[langOf(locale)]; ok {
		if v, ok := set[key]; ok {
			return v
		}
	}
	if v, ok := labelsEN[key]; ok {
		return v
	}
	return key
}

// Labels returns a copy of the dictionary for locale, with English filling the gaps.
func LabelSet(locale string) map[string]string {
	out := make(map[string]string, len(labelsEN))
	for k, v := range labelsEN {
		out[k] = v
	}
	for k, v := range labelSets[langOf(locale)] {
		out[k] = v
	}
	return out
}

// Locales lists the languages that have a label dictionary.
func Locales() []string { return []string{"en", "ur", "ar"} }

// IsRTL reports whether a locale is written right to left.
func IsRTL(locale string) bool {
	switch langOf(locale) {
	case "ur", "ar", "fa", "he", "ps", "sd":
		return true
	}
	return false
}
