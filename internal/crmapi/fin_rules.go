package crmapi

// Finance portal — pure rules: entry shapes per type (brief FB0 §1), rights matrix (F-D2, F-D12),
// money rounding. No DB access here; unit-tested in fin_rules_test.go.

import (
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
)

var finEntryTypes = map[string]struct{}{
	"expense": {}, "contribution": {}, "income": {}, "transfer": {}, "adjustment": {},
}

var finEntryStatuses = map[string]struct{}{"to_verify": {}, "verified": {}, "needs_category": {}}

// finAccountRef / finCategoryRef / finPersonRef are the resolved references of an entry.
type finAccountRef struct {
	ID       uuid.UUID
	Code     string
	Kind     string
	IsActive bool
}

type finCategoryRef struct {
	ID       uuid.UUID
	Code     string
	Kind     string
	IsActive bool
}

type finPersonRef struct {
	ID             uuid.UUID
	OwnerAccountID *uuid.UUID
	IsActive       bool
}

type finLineRef struct {
	ID        uuid.UUID
	ProjectID uuid.UUID
}

// finEntryDraft is an entry after parsing, with its references resolved (nil = not set or unknown;
// the *Set flags say the request named an id that does not exist).
type finEntryDraft struct {
	Type       string
	OccurredOn string
	Amount     float64
	Currency   string
	Rate       *float64
	AdjSign    *int
	ForPeriod  *string
	Comment    *string
	Source     string // manual unless imported
	Status     string

	From        *finAccountRef
	To          *finAccountRef
	Category    *finCategoryRef
	Person      *finPersonRef
	ProjectID   *uuid.UUID
	ProjectLine *finLineRef

	FromSet, ToSet, CategorySet, PersonSet, ProjectSet, ProjectLineSet bool
	ProjectActive                                                      bool

	// Unchanged* = this reference is the entry's current value (an inactive one may stay on edit).
	UnchangedFrom, UnchangedTo, UnchangedCategory, UnchangedPerson bool
}

// finEntryValues is what gets written.
type finEntryValues struct {
	OccurredOn time.Time
	Rate       float64
	ForPeriod  *time.Time
	Comment    *string
}

func finRound2(v float64) float64 { return math.Round(v*100) / 100 }

func finHasAtMostDecimals(v float64, n int) bool {
	p := math.Pow10(n)
	return math.Abs(v*p-math.Round(v*p)) < 1e-6
}

func finMoneyKinds(kinds ...string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, k := range kinds {
		out[k] = struct{}{}
	}
	return out
}

// finValidateEntry checks one entry against the type rules. defaultRate is fin_settings.eur_rate.
func finValidateEntry(d finEntryDraft, defaultRate float64) (finEntryValues, map[string]string) {
	fields := map[string]string{}
	var out finEntryValues

	if _, ok := finEntryTypes[d.Type]; !ok {
		fields["type"] = "Unknown type"
		return out, fields
	}
	if day, ok := finParseDate(d.OccurredOn); ok {
		out.OccurredOn = day
	} else {
		fields["occurredOn"] = "Required (YYYY-MM-DD)"
	}
	switch {
	case d.Amount <= 0 || math.IsNaN(d.Amount) || math.IsInf(d.Amount, 0):
		fields["amount"] = "Must be greater than 0"
	case d.Amount >= 1e11:
		fields["amount"] = "Too large"
	case !finHasAtMostDecimals(d.Amount, 2):
		fields["amount"] = "At most 2 decimals"
	}
	switch d.Currency {
	case "PLN":
		out.Rate = 1
		if d.Rate != nil && *d.Rate != 1 {
			fields["rate"] = "PLN entries have rate 1"
		}
	case "EUR":
		out.Rate = defaultRate
		if d.Rate != nil {
			out.Rate = *d.Rate
		}
		if out.Rate <= 0 || out.Rate > 100 || !finHasAtMostDecimals(out.Rate, 4) {
			fields["rate"] = "Must be between 0 and 100, at most 4 decimals"
		}
	default:
		fields["currency"] = "PLN or EUR"
	}
	if d.Comment != nil {
		c := strings.TrimSpace(*d.Comment)
		if len([]rune(c)) > 1000 {
			fields["comment"] = "At most 1000 characters"
		}
		if c != "" {
			out.Comment = &c
		}
	}

	accountKind := func(field string, ref *finAccountRef, set, unchanged bool, allowed map[string]struct{}) {
		if ref == nil {
			if set {
				fields[field] = "Unknown account"
			} else {
				fields[field] = "Required"
			}
			return
		}
		if _, ok := allowed[ref.Kind]; !ok {
			fields[field] = "Not allowed for this type"
			return
		}
		if !ref.IsActive && !unchanged && d.Source == "manual" {
			fields[field] = "Account is not active"
		}
	}
	mustBeEmpty := func(field string, set bool) {
		if set {
			fields[field] = "Not used for this type"
		}
	}

	switch d.Type {
	case "expense":
		accountKind("fromAccountId", d.From, d.FromSet, d.UnchangedFrom, finMoneyKinds("bank", "cash", "credit", "owner", "legacy"))
		if d.From != nil && d.From.Kind == "legacy" && d.Source == "manual" && !d.UnchangedFrom {
			fields["fromAccountId"] = "Not allowed for this type"
		}
		mustBeEmpty("toAccountId", d.ToSet)
		switch {
		case d.Category == nil && d.CategorySet:
			fields["categoryId"] = "Unknown category"
		case d.Category == nil && d.Status != "needs_category":
			fields["categoryId"] = "Required"
		case d.Category != nil && d.Category.Kind != "expense":
			fields["categoryId"] = "Not an expense category"
		case d.Category != nil && !d.Category.IsActive && !d.UnchangedCategory:
			fields["categoryId"] = "Category is not active"
		}
		if d.Category != nil && (d.Category.Code == "salary" || d.Category.Code == "contractor") {
			if d.ForPeriod == nil || strings.TrimSpace(*d.ForPeriod) == "" {
				fields["forPeriod"] = "Required for Salary and Contractor"
			}
		}
	case "contribution":
		accountKind("fromAccountId", d.From, d.FromSet, d.UnchangedFrom, finMoneyKinds("owner"))
		accountKind("toAccountId", d.To, d.ToSet, d.UnchangedTo, finMoneyKinds("bank", "cash"))
		mustBeEmpty("categoryId", d.CategorySet)
	case "income":
		mustBeEmpty("fromAccountId", d.FromSet)
		accountKind("toAccountId", d.To, d.ToSet, d.UnchangedTo, finMoneyKinds("bank", "cash"))
		if d.Category != nil && d.Category.Kind != "income" {
			fields["categoryId"] = "Not an income category"
		} else if d.Category == nil && d.CategorySet {
			fields["categoryId"] = "Unknown category"
		}
		if !d.ProjectSet && d.Source == "manual" && d.Status != "needs_category" {
			fields["projectId"] = "Required for client payments"
		}
	case "transfer":
		accountKind("fromAccountId", d.From, d.FromSet, d.UnchangedFrom, finMoneyKinds("bank", "cash"))
		accountKind("toAccountId", d.To, d.ToSet, d.UnchangedTo, finMoneyKinds("bank", "cash"))
		if d.From != nil && d.To != nil && d.From.ID == d.To.ID {
			fields["toAccountId"] = "Must differ from the source"
		}
		mustBeEmpty("categoryId", d.CategorySet)
	case "adjustment":
		accountKind("fromAccountId", d.From, d.FromSet, d.UnchangedFrom, finMoneyKinds("bank", "cash", "credit", "legacy"))
		mustBeEmpty("toAccountId", d.ToSet)
		mustBeEmpty("categoryId", d.CategorySet)
		if d.AdjSign == nil || (*d.AdjSign != 1 && *d.AdjSign != -1) {
			fields["adjSign"] = "Must be 1 or -1"
		}
		if out.Comment == nil {
			fields["comment"] = "A reason is required"
		}
	}
	if d.Type != "adjustment" && d.AdjSign != nil {
		fields["adjSign"] = "Only for adjustments"
	}

	// Paid by (F-D3): any money from Owner Banaszek names the person (Paulina / Norbert).
	if d.From != nil && d.From.Code == "owner_banaszek" && d.Source == "manual" {
		if d.Person == nil || d.Person.OwnerAccountID == nil || *d.Person.OwnerAccountID != d.From.ID {
			fields["personId"] = "Paid by is required for Owner Banaszek"
		}
	}
	if d.Person == nil && d.PersonSet {
		fields["personId"] = "Unknown person"
	} else if d.Person != nil && !d.Person.IsActive && !d.UnchangedPerson {
		fields["personId"] = "Person is not active"
	}

	if d.ProjectSet && d.ProjectID == nil {
		fields["projectId"] = "Unknown project"
	}
	if d.ProjectLineSet {
		switch {
		case d.ProjectLine == nil:
			fields["projectLineId"] = "Unknown project line"
		case d.ProjectID == nil || d.ProjectLine.ProjectID != *d.ProjectID:
			fields["projectLineId"] = "Line belongs to another project"
		}
	}

	if d.ForPeriod != nil && strings.TrimSpace(*d.ForPeriod) != "" {
		if d.Type != "expense" {
			fields["forPeriod"] = "Only for expenses"
		} else if m, ok := finParseMonth(*d.ForPeriod); ok {
			out.ForPeriod = &m
		} else {
			fields["forPeriod"] = "Use YYYY-MM"
		}
	}
	return out, fields
}

// ---- rights (F-D2, F-D12; board "Rights matrix") ------------------------------------------------

type finEntryState struct {
	CreatedBy   *uuid.UUID
	Status      string
	Deleted     bool
	MonthClosed bool
}

// finCanEdit: owner always; manager while the month is open; basic only own "to verify" entries
// while the month is open. Delete follows the same rule.
func finCanEdit(role string, actorID uuid.UUID, e finEntryState) bool {
	if e.Deleted {
		return false
	}
	switch role {
	case finRoleOwner:
		return true
	case finRoleManager:
		return !e.MonthClosed
	case finRoleBasic:
		return !e.MonthClosed && e.Status == "to_verify" && e.CreatedBy != nil && *e.CreatedBy == actorID
	}
	return false
}

func finCanVerify(role string, e finEntryState) bool {
	if e.Deleted || e.Status != "to_verify" {
		return false
	}
	return role == finRoleOwner || (role == finRoleManager && !e.MonthClosed)
}

// finDirection: in (income, contribution, +adjustment), out (expense, −adjustment), move (transfer).
func finDirection(entryType string, adjSign *int) string {
	switch entryType {
	case "income", "contribution":
		return "in"
	case "expense":
		return "out"
	case "adjustment":
		if adjSign != nil && *adjSign > 0 {
			return "in"
		}
		return "out"
	}
	return "move"
}
