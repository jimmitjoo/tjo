package database

import "testing"

// ColumnFor names a table's tenant column as a scoped query finds it, and
// Validate refuses what WithTenancy refuses.
func TestTenantScopeColumnForAndValidate(t *testing.T) {
	s := TenantScope{Column: "tenant_id", Tables: []string{"invoices", "Orders"}, Columns: map[string]string{"projects": "org_id", "orders": "shop_id"}}
	for table, want := range map[string]string{
		"invoices":        "tenant_id",
		"INVOICES":        "tenant_id",
		`"invoices"`:      "tenant_id",
		"public.invoices": "tenant_id",
		"projects":        "org_id",
		"orders":          "shop_id",
		"countries":       "",
	} {
		if got := s.ColumnFor(table); got != want {
			t.Errorf("ColumnFor(%q) = %q, want %q", table, got, want)
		}
	}
	if err := s.Validate(DialectQuestion); err != nil {
		t.Errorf("Validate: %v", err)
	}
	for name, bad := range map[string]TenantScope{
		"no table":        {Column: "tenant_id"},
		"no column":       {Tables: []string{"invoices"}},
		"a bad column":    {Column: "tenant id", Tables: []string{"invoices"}},
		"a bad table":     {Column: "tenant_id", Tables: []string{"in;voices"}},
		"a dotted column": {Column: "t.tenant_id", Tables: []string{"invoices"}},
	} {
		if bad.Validate(DialectQuestion) == nil {
			t.Errorf("%s: Validate = nil", name)
		}
	}
}
