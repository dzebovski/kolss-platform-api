package crmapi

import (
	"testing"

	"github.com/google/uuid"
)

func TestFinValidateEntryTypes(t *testing.T) {
	bank := &finAccountRef{ID: uuid.New(), Code: "bank", Kind: "bank", IsActive: true}
	cash := &finAccountRef{ID: uuid.New(), Code: "cash", Kind: "cash", IsActive: true}
	nick := &finAccountRef{ID: uuid.New(), Code: "owner_nick", Kind: "owner", IsActive: true}
	banaszek := &finAccountRef{ID: uuid.New(), Code: "owner_banaszek", Kind: "owner", IsActive: true}
	legacy := &finAccountRef{ID: uuid.New(), Code: "legacy", Kind: "legacy", IsActive: false}
	fuel := &finCategoryRef{ID: uuid.New(), Code: "fuel", Kind: "expense", IsActive: true}
	salary := &finCategoryRef{ID: uuid.New(), Code: "salary", Kind: "expense", IsActive: true}
	paulina := &finPersonRef{ID: uuid.New(), OwnerAccountID: &banaszek.ID, IsActive: true}
	stranger := &finPersonRef{ID: uuid.New(), IsActive: true}
	project := uuid.New()
	period := "2026-11"
	reason := "counted"
	plus := 1

	base := func(typ string) finEntryDraft {
		return finEntryDraft{Type: typ, OccurredOn: "2026-12-17", Amount: 500, Currency: "PLN", Source: "manual", Status: "to_verify"}
	}
	with := func(d finEntryDraft, f func(*finEntryDraft)) finEntryDraft { f(&d); return d }

	cases := []struct {
		name  string
		draft finEntryDraft
		want  string // "" = valid, else a field that must fail
	}{
		{"expense ok", with(base("expense"), func(d *finEntryDraft) { d.From, d.FromSet, d.Category, d.CategorySet = cash, true, fuel, true }), ""},
		{"expense needs category", with(base("expense"), func(d *finEntryDraft) { d.From, d.FromSet = cash, true }), "categoryId"},
		{"imported expense without category", with(base("expense"), func(d *finEntryDraft) {
			d.From, d.FromSet, d.Status, d.Source = bank, true, "needs_category", "bank"
		}), ""},
		{"salary needs period", with(base("expense"), func(d *finEntryDraft) { d.From, d.FromSet, d.Category, d.CategorySet = bank, true, salary, true }), "forPeriod"},
		{"salary with period", with(base("expense"), func(d *finEntryDraft) {
			d.From, d.FromSet, d.Category, d.CategorySet, d.ForPeriod = bank, true, salary, true, &period
		}), ""},
		{"expense cannot have a to account", with(base("expense"), func(d *finEntryDraft) {
			d.From, d.FromSet, d.Category, d.CategorySet, d.To, d.ToSet = cash, true, fuel, true, bank, true
		}), "toAccountId"},
		{"manual expense cannot use the legacy account", with(base("expense"), func(d *finEntryDraft) {
			d.From, d.FromSet, d.Category, d.CategorySet = legacy, true, fuel, true
		}), "fromAccountId"},
		{"owner Banaszek requires Paid by", with(base("expense"), func(d *finEntryDraft) {
			d.From, d.FromSet, d.Category, d.CategorySet = banaszek, true, fuel, true
		}), "personId"},
		{"owner Banaszek paid by a non-owner person", with(base("expense"), func(d *finEntryDraft) {
			d.From, d.FromSet, d.Category, d.CategorySet, d.Person, d.PersonSet = banaszek, true, fuel, true, stranger, true
		}), "personId"},
		{"owner Banaszek paid by Paulina", with(base("expense"), func(d *finEntryDraft) {
			d.From, d.FromSet, d.Category, d.CategorySet, d.Person, d.PersonSet = banaszek, true, fuel, true, paulina, true
		}), ""},
		{"contribution from owner to bank", with(base("contribution"), func(d *finEntryDraft) { d.From, d.FromSet, d.To, d.ToSet = nick, true, bank, true }), ""},
		{"contribution must come from an owner", with(base("contribution"), func(d *finEntryDraft) { d.From, d.FromSet, d.To, d.ToSet = cash, true, bank, true }), "fromAccountId"},
		{"income needs a project", with(base("income"), func(d *finEntryDraft) { d.To, d.ToSet = bank, true }), "projectId"},
		{"income with project", with(base("income"), func(d *finEntryDraft) { d.To, d.ToSet, d.ProjectID, d.ProjectSet = bank, true, &project, true }), ""},
		{"income has no from account", with(base("income"), func(d *finEntryDraft) {
			d.To, d.ToSet, d.ProjectID, d.ProjectSet, d.From, d.FromSet = bank, true, &project, true, cash, true
		}), "fromAccountId"},
		{"transfer bank to cash", with(base("transfer"), func(d *finEntryDraft) { d.From, d.FromSet, d.To, d.ToSet = bank, true, cash, true }), ""},
		{"transfer to itself", with(base("transfer"), func(d *finEntryDraft) { d.From, d.FromSet, d.To, d.ToSet = bank, true, bank, true }), "toAccountId"},
		{"adjustment needs a reason", with(base("adjustment"), func(d *finEntryDraft) { d.From, d.FromSet, d.AdjSign = cash, true, &plus }), "comment"},
		{"adjustment ok", with(base("adjustment"), func(d *finEntryDraft) { d.From, d.FromSet, d.AdjSign, d.Comment = cash, true, &plus, &reason }), ""},
		{"amount must be positive", with(base("transfer"), func(d *finEntryDraft) { d.From, d.FromSet, d.To, d.ToSet, d.Amount = bank, true, cash, true, -5 }), "amount"},
		{"amount has at most 2 decimals", with(base("transfer"), func(d *finEntryDraft) { d.From, d.FromSet, d.To, d.ToSet, d.Amount = bank, true, cash, true, 1.005 }), "amount"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, fields := finValidateEntry(tc.draft, 4.44)
			if tc.want == "" && len(fields) > 0 {
				t.Fatalf("want valid, got %v", fields)
			}
			if tc.want != "" {
				if _, ok := fields[tc.want]; !ok {
					t.Fatalf("want error on %s, got %v", tc.want, fields)
				}
			}
		})
	}
}

func TestFinValidateEntryEURRate(t *testing.T) {
	bank := &finAccountRef{ID: uuid.New(), Kind: "bank", IsActive: true}
	cash := &finAccountRef{ID: uuid.New(), Kind: "cash", IsActive: true}
	d := finEntryDraft{Type: "transfer", OccurredOn: "2026-12-17", Amount: 2000, Currency: "EUR", Source: "manual",
		From: bank, FromSet: true, To: cash, ToSet: true}
	vals, fields := finValidateEntry(d, 4.44)
	if len(fields) > 0 || vals.Rate != 4.44 {
		t.Fatalf("default EUR rate: %v %v", vals.Rate, fields)
	}
	custom := 4.3125
	d.Rate = &custom
	if vals, _ := finValidateEntry(d, 4.44); vals.Rate != custom {
		t.Fatalf("custom rate not kept: %v", vals.Rate)
	}
	d.Currency, d.Rate = "PLN", &custom
	if _, fields := finValidateEntry(d, 4.44); fields["rate"] == "" {
		t.Fatal("PLN with a rate other than 1 must fail")
	}
	d.Rate = nil
	if vals, fields := finValidateEntry(d, 4.44); len(fields) > 0 || vals.Rate != 1 {
		t.Fatalf("PLN rate: %v %v", vals.Rate, fields)
	}
}

func TestFinRightsMatrix(t *testing.T) {
	me, other := uuid.New(), uuid.New()
	own := finEntryState{CreatedBy: &me, Status: "to_verify"}
	foreign := finEntryState{CreatedBy: &other, Status: "to_verify"}
	verified := finEntryState{CreatedBy: &me, Status: "verified"}
	closed := finEntryState{CreatedBy: &me, Status: "to_verify", MonthClosed: true}
	deleted := finEntryState{CreatedBy: &me, Status: "to_verify", Deleted: true}

	checks := []struct {
		role  string
		state finEntryState
		edit  bool
		verif bool
	}{
		{finRoleBasic, own, true, false},
		{finRoleBasic, foreign, false, false},
		{finRoleBasic, verified, false, false},
		{finRoleBasic, closed, false, false},
		{finRoleManager, foreign, true, true},
		{finRoleManager, verified, true, false},
		{finRoleManager, closed, false, false},
		{finRoleOwner, closed, true, true},
		{finRoleOwner, deleted, false, false},
		{"", own, false, false},
	}
	for _, c := range checks {
		if got := finCanEdit(c.role, me, c.state); got != c.edit {
			t.Errorf("edit role=%q state=%+v: got %v", c.role, c.state, got)
		}
		if got := finCanVerify(c.role, c.state); got != c.verif {
			t.Errorf("verify role=%q state=%+v: got %v", c.role, c.state, got)
		}
	}
}

func TestFinDiff(t *testing.T) {
	got := finDiff([]byte(`{"amount":450,"person_id":null,"comment":"x"}`), []byte(`{"amount":500,"person_id":"p","comment":"x"}`))
	if len(got) != 2 || got["amount"][0] != float64(450) || got["person_id"][1] != "p" {
		t.Fatalf("diff = %v", got)
	}
}

func TestFinNormalizeFile(t *testing.T) {
	if mime, code, _ := finNormalizeFile(finFileRequest{FileName: "statement.CSV", MimeType: "application/vnd.ms-excel", SizeBytes: 100, Purpose: "import"}); code != "" || mime != "text/csv" {
		t.Fatalf("csv by extension: %s %s", mime, code)
	}
	if _, code, _ := finNormalizeFile(finFileRequest{FileName: "scan.pdf", MimeType: "application/pdf", SizeBytes: 2 << 20}); code != finErrFileTooLarge {
		t.Fatalf("2 MB pdf: %s", code)
	}
	if _, code, _ := finNormalizeFile(finFileRequest{FileName: "photo.heic", MimeType: "image/heic", SizeBytes: 100}); code != finErrFileType {
		t.Fatalf("heic: %s", code)
	}
	if _, code, _ := finNormalizeFile(finFileRequest{FileName: "r.jpg", MimeType: "image/jpeg", SizeBytes: finMaxFileBytes}); code != "" {
		t.Fatalf("exactly 1 MB must pass: %s", code)
	}
}

func TestFinSalaryStatus(t *testing.T) {
	rate := 4800.0
	for _, c := range []struct {
		rate *float64
		paid float64
		want string
	}{{nil, 100, "rate_not_set"}, {&rate, 0, "not_paid"}, {&rate, 2000, "partly_paid"}, {&rate, 4800, "paid"}} {
		if got, _ := finSalaryStatus(c.rate, c.paid); got != c.want {
			t.Errorf("rate %v paid %v: %s", c.rate, c.paid, got)
		}
	}
}
