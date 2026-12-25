-- +goose Up
-- The ready-made salary structure had no loan component, so an advance given to staff was never taken back from the
-- salary. Only a structure that is still exactly the ready-made one (basic and allowance) is completed.
INSERT INTO payroll.components (id, tenant_id, company_id, code, name, kind, calc, formula, taxable, account_role, sort_order)
SELECT gen_random_uuid(), s.tenant_id, s.company_id, 'LOAN', 'Loan installment', 'deduction', 'formula', 'LOAN_DUE', false, 'staff_advances', 90
FROM payroll.structures s
WHERE s.code = 'STANDARD'
  AND (SELECT array_agg(c.code ORDER BY c.code) FROM payroll.structure_lines l JOIN payroll.components c ON c.id = l.component_id WHERE l.structure_id = s.id) = ARRAY['ALLOWANCE', 'BASIC']
  AND NOT EXISTS (SELECT 1 FROM payroll.components c WHERE c.company_id = s.company_id AND c.code = 'LOAN');

INSERT INTO payroll.structure_lines (id, tenant_id, structure_id, component_id, sort_order)
SELECT gen_random_uuid(), s.tenant_id, s.id, c.id, (SELECT max(l.sort_order) + 1 FROM payroll.structure_lines l WHERE l.structure_id = s.id)
FROM payroll.structures s JOIN payroll.components c ON c.company_id = s.company_id AND c.code = 'LOAN' AND c.formula = 'LOAN_DUE'
WHERE s.code = 'STANDARD'
  AND (SELECT array_agg(x.code ORDER BY x.code) FROM payroll.structure_lines l JOIN payroll.components x ON x.id = l.component_id WHERE l.structure_id = s.id) = ARRAY['ALLOWANCE', 'BASIC'];

-- +goose Down
SELECT 1;
