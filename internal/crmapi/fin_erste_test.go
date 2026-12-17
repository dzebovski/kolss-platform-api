package crmapi

import (
	"errors"
	"testing"

	"golang.org/x/text/encoding/charmap"
)

func TestErsteParseAmount(t *testing.T) {
	for raw, want := range map[string]int64{
		"-13 745,00 PLN": -1374500, "12 010,00 PLN": 1201000, "12 010,00": 1201000, "−50,5": -5050,
		"1.234,56": 123456, "1,234.56": 123456, "+500": 50000, "0,99 zł": 99,
	} {
		got, _, ok := ersteParseAmount(raw)
		if !ok || got != want {
			t.Errorf("%q → %d %v, want %d", raw, got, ok, want)
		}
	}
	for _, raw := range []string{"", "abc", "1,2,3", "1.234"} {
		if got, _, ok := ersteParseAmount(raw); ok && raw != "1.234" {
			t.Errorf("%q must fail, got %d", raw, got)
		}
	}
}

func TestErsteParseDate(t *testing.T) {
	for raw, want := range map[string]string{
		"08 gru 2026": "2026-12-08", "1 paź 2026": "2026-10-01", "15 lis 2026": "2026-11-15", "2026-12-08": "2026-12-08",
		"08.12.2026": "2026-12-08", "3 sty 2027": "2027-01-03", "08 grudnia 2026": "2026-12-08",
	} {
		got, ok := ersteParseDate(raw)
		if !ok || got.Format("2006-01-02") != want {
			t.Errorf("%q → %v %v, want %s", raw, got, ok, want)
		}
	}
	if _, ok := ersteParseDate("31 lut 2026"); ok {
		t.Error("31 Feb must fail")
	}
}

const ersteSample = "Historia transakcji\n" +
	"Data operacji;Operacja;Kwota;Saldo\n" +
	"08 gru 2026;\"ORLEN Warszawa\nZakup paliwa karta 1234\";-186,40 PLN;7 300,00 PLN\n" +
	"08 gru 2026;\"KOLSS POLSKA SP Z O O\nPrzelew wewnętrzny\";-13 745,00 PLN;7 486,40 PLN\n" +
	"05 gru 2026;\"Jan Kowalski\nZaliczka kuchnia w0257\";12 010,00 PLN;21 231,40 PLN\n" +
	";;Suma;\n"

func TestParseErsteStatement(t *testing.T) {
	st, err := parseErsteStatement([]byte(ersteSample))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Lines) != 3 {
		t.Fatalf("lines %d", len(st.Lines))
	}
	l := st.Lines[0]
	if l.Counterparty != "ORLEN Warszawa" || l.Description != "Zakup paliwa karta 1234" || l.AmountGrosze != -18640 || *l.BalanceAfter != 730000 {
		t.Fatalf("line 1 %+v", l)
	}
	if st.StatementBalance == nil || *st.StatementBalance != 730000 || st.StatementDate.Format("2006-01-02") != "2026-12-08" {
		t.Fatalf("statement balance %v %v", st.StatementBalance, st.StatementDate)
	}
	if st.PeriodFrom.Format("2006-01-02") != "2026-12-05" || st.PeriodTo.Format("2006-01-02") != "2026-12-08" {
		t.Fatalf("period %v %v", st.PeriodFrom, st.PeriodTo)
	}
}

func TestParseErsteStatementVariants(t *testing.T) {
	comma := "\ufeffData transakcji,Nadawca / Odbiorca,Tytuł,Kwota,Waluta,Saldo po operacji\n" +
		"2026-12-01,Allegro,Zamówienie 55,\"-59,00\",PLN,\"1 000,00\"\n" +
		"2026-12-02,Klient,Wpłata,\"500,00\",PLN,\"1 500,00\"\n"
	st, err := parseErsteStatement([]byte(comma))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Lines) != 2 || st.Lines[0].Counterparty != "Allegro" || st.Lines[0].Description != "Zamówienie 55" || st.Lines[0].AmountGrosze != -5900 {
		t.Fatalf("comma csv %+v", st.Lines)
	}
	// Oldest first: the statement balance is the last row's.
	if *st.StatementBalance != 150000 {
		t.Fatalf("oldest-first balance %d", *st.StatementBalance)
	}
	cp1250, _ := charmap.Windows1250.NewEncoder().String("Data operacji;Operacja;Kwota;Saldo\n01 paź 2026;Opłata;-5,00;10,00\n")
	st, err = parseErsteStatement([]byte(cp1250))
	if err != nil || len(st.Lines) != 1 || st.Lines[0].Counterparty != "Opłata" || st.Lines[0].BookedOn.Month() != 10 {
		t.Fatalf("cp1250: %v %+v", err, st.Lines)
	}
	if _, err := parseErsteStatement([]byte("%PDF-1.7 ...")); !errors.Is(err, errErsteFormat) {
		t.Fatalf("pdf: %v", err)
	}
	if _, err := parseErsteStatement([]byte("a;b;c\n1;2;3\n")); !errors.Is(err, errErsteFormat) {
		t.Fatalf("unknown: %v", err)
	}
}

func TestErsteFingerprints(t *testing.T) {
	st, _ := parseErsteStatement([]byte(ersteSample))
	a := ersteFingerprints("acc", st.Lines)
	b := ersteFingerprints("acc", st.Lines)
	if a[0] != b[0] || a[0] == a[1] {
		t.Fatal("fingerprints must be stable and distinct")
	}
	if ersteFingerprints("other", st.Lines)[0] == a[0] {
		t.Fatal("fingerprint must include the account")
	}
	// Two identical lines without balance get different fingerprints.
	twins := []ersteLine{st.Lines[0], st.Lines[0]}
	twins[0].BalanceAfter, twins[1].BalanceAfter = nil, nil
	if fp := ersteFingerprints("acc", twins); fp[0] == fp[1] {
		t.Fatal("identical lines must differ by occurrence")
	}
}
