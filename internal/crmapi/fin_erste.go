package crmapi

// Finance portal — Erste Bank Polska statement parser (F7). Pure: bytes in, lines out.
//
// The statement columns (PDF "Historia transakcji"): `Data operacji` (`08 gru 2026`), `Operacja`
// (counterparty + description), `Kwota` (`-13 745,00 PLN`), `Saldo`; newest first. The parser accepts
// the CSV export of that table: `;` or `,` separated, UTF-8 (with or without BOM) or CP1250, Polish
// month abbreviations or numeric dates, and tolerates the usual header aliases. PDF is rejected.

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/unicode/norm"
)

var errErsteFormat = errors.New("statement format not recognised")

type ersteLine struct {
	LineNo       int // 1-based data row in the file
	BookedOn     time.Time
	AmountGrosze int64 // signed
	Currency     string
	Counterparty string
	Description  string
	BalanceAfter *int64
}

type ersteStatement struct {
	Lines            []ersteLine
	StatementBalance *int64 // balance after the newest line
	StatementDate    *time.Time
	PeriodFrom       *time.Time
	PeriodTo         *time.Time
}

var ersteMonths = map[string]time.Month{
	"sty": time.January, "lut": time.February, "mar": time.March, "kwi": time.April, "maj": time.May, "cze": time.June,
	"lip": time.July, "sie": time.August, "wrz": time.September, "paz": time.October, "lis": time.November, "gru": time.December,
	// English fallbacks
	"jan": time.January, "feb": time.February, "apr": time.April, "may": time.May, "jun": time.June, "jul": time.July,
	"aug": time.August, "sep": time.September, "oct": time.October, "nov": time.November, "dec": time.December,
}

// ersteFold lowercases and strips Polish diacritics (ł → l) for header and month matching.
func ersteFold(s string) string {
	s = norm.NFD.String(strings.ToLower(strings.TrimSpace(s)))
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Mn, r):
		case r == 'ł':
			b.WriteRune('l')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func ersteParseDate(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{"2006-01-02", "02.01.2006", "02-01-2006", "02/01/2006", "2.1.2006", "2006.01.02", "2006/01/02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	if len(raw) > 10 {
		if t, err := time.Parse("2006-01-02", raw[:10]); err == nil { // ISO with time
			return t, true
		}
	}
	parts := strings.Fields(ersteFold(raw))
	if len(parts) == 3 {
		day, err1 := strconv.Atoi(parts[0])
		year, err2 := strconv.Atoi(parts[2])
		month, ok := ersteMonths[strings.TrimSuffix(firstRunes(parts[1], 3), ".")]
		if err1 == nil && err2 == nil && ok && day >= 1 && day <= 31 {
			t := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
			if t.Day() == day {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

func firstRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// ersteParseAmount: "-13 745,00 PLN", "12 010,00", "1.234,56", "1234.56", "−50,00" → grosze + currency.
func ersteParseAmount(raw string) (int64, string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, "", false
	}
	currency := ""
	for _, c := range []string{"PLN", "EUR", "USD", "zł", "zl"} {
		if strings.HasSuffix(strings.ToUpper(s), strings.ToUpper(c)) {
			currency = strings.ToUpper(c)
			if currency == "ZŁ" || currency == "ZL" {
				currency = "PLN"
			}
			s = strings.TrimSpace(s[:len(s)-len(c)])
			break
		}
	}
	s = strings.NewReplacer(" ", "", " ", "", " ", "", "−", "-", "–", "-", "'", "").Replace(s)
	neg := false
	if strings.HasPrefix(s, "-") {
		neg, s = true, s[1:]
	} else if strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	lastComma, lastDot := strings.LastIndex(s, ","), strings.LastIndex(s, ".")
	switch {
	case lastComma >= 0 && lastDot >= 0:
		if lastComma > lastDot { // 1.234,56
			s = strings.ReplaceAll(s, ".", "")
			s = strings.Replace(s, ",", ".", 1)
		} else { // 1,234.56
			s = strings.ReplaceAll(s, ",", "")
		}
	case lastComma >= 0:
		s = strings.Replace(s, ",", ".", 1)
	}
	if s == "" || strings.Count(s, ".") > 1 {
		return 0, "", false
	}
	whole, frac := s, ""
	if i := strings.Index(s, "."); i >= 0 {
		whole, frac = s[:i], s[i+1:]
	}
	if len(frac) > 2 || whole == "" && frac == "" {
		return 0, "", false
	}
	for len(frac) < 2 {
		frac += "0"
	}
	if whole == "" {
		whole = "0"
	}
	n, err := strconv.ParseInt(whole+frac, 10, 64)
	if err != nil {
		return 0, "", false
	}
	if neg {
		n = -n
	}
	return n, currency, true
}

type ersteColumns struct{ date, op, amount, balance, counterparty, description, currency int }

func ersteFindColumns(header []string) (ersteColumns, bool) {
	c := ersteColumns{-1, -1, -1, -1, -1, -1, -1}
	for i, h := range header {
		f := ersteFold(strings.Trim(h, "\ufeff\" "))
		switch {
		case c.date < 0 && (f == "data operacji" || f == "data transakcji" || f == "data ksiegowania" || f == "data" || f == "date" ||
			strings.HasPrefix(f, "data operacji") || strings.HasPrefix(f, "data transakcji")):
			c.date = i
		case c.amount < 0 && (f == "kwota" || strings.HasPrefix(f, "kwota operacji") || strings.HasPrefix(f, "kwota transakcji") || f == "amount"):
			c.amount = i
		case c.balance < 0 && (strings.HasPrefix(f, "saldo") || f == "balance" || f == "balance after"):
			c.balance = i
		case c.op < 0 && (f == "operacja" || f == "opis operacji"):
			c.op = i
		case c.counterparty < 0 && (strings.Contains(f, "nadawca") || strings.Contains(f, "odbiorca") || strings.Contains(f, "kontrahent") || f == "counterparty"):
			c.counterparty = i
		case c.description < 0 && (f == "tytul" || f == "tytul operacji" || f == "opis" || f == "description" || f == "szczegoly"):
			c.description = i
		case c.currency < 0 && (f == "waluta" || f == "currency"):
			c.currency = i
		}
	}
	ok := c.date >= 0 && c.amount >= 0 && (c.op >= 0 || c.counterparty >= 0 || c.description >= 0)
	return c, ok
}

func ersteDecode(data []byte) string {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if utf8.Valid(data) {
		return string(data)
	}
	if out, err := charmap.Windows1250.NewDecoder().Bytes(data); err == nil {
		return string(out)
	}
	return string(data)
}

func ersteCell(row []string, i int) string {
	if i < 0 || i >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[i])
}

func ersteSpace(s string) string { return strings.Join(strings.Fields(s), " ") }

// parseErsteStatement parses the CSV export. Lines keep the file order; LineNo counts data rows.
func parseErsteStatement(data []byte) (ersteStatement, error) {
	var st ersteStatement
	if bytes.HasPrefix(data, []byte("%PDF")) {
		return st, fmt.Errorf("%w: PDF is not parsed, upload the CSV export", errErsteFormat)
	}
	text := ersteDecode(data)
	// Try ";" first (Polish bank exports), then "," and tab; the header row may follow a preamble.
	var records [][]string
	headerAt := -1
	var cols ersteColumns
	for _, delim := range []rune{';', ',', '\t'} {
		reader := csv.NewReader(strings.NewReader(text))
		reader.Comma = delim
		reader.FieldsPerRecord = -1
		reader.LazyQuotes = true
		recs, err := reader.ReadAll()
		if err != nil {
			continue
		}
		for i, rec := range recs {
			if i > 30 {
				break
			}
			if c, ok := ersteFindColumns(rec); ok {
				records, headerAt, cols = recs, i, c
				break
			}
		}
		if headerAt >= 0 {
			break
		}
	}
	if headerAt < 0 {
		return st, fmt.Errorf("%w: no header with Data operacji / Kwota", errErsteFormat)
	}
	lineNo := 0
	for _, rec := range records[headerAt+1:] {
		if strings.TrimSpace(strings.Join(rec, "")) == "" {
			continue
		}
		day, ok := ersteParseDate(ersteCell(rec, cols.date))
		if !ok {
			continue // footer / summary rows
		}
		amount, currency, ok := ersteParseAmount(ersteCell(rec, cols.amount))
		if !ok || amount == 0 {
			continue
		}
		lineNo++
		line := ersteLine{LineNo: lineNo, BookedOn: day, AmountGrosze: amount, Currency: currency}
		if c := ersteCell(rec, cols.currency); c != "" {
			line.Currency = strings.ToUpper(c)
		}
		if line.Currency == "" {
			line.Currency = "PLN"
		}
		if b, _, ok := ersteParseAmount(ersteCell(rec, cols.balance)); ok {
			line.BalanceAfter = &b
		}
		op := ersteCell(rec, cols.op)
		if cols.counterparty >= 0 {
			line.Counterparty = ersteSpace(ersteCell(rec, cols.counterparty))
			desc := ersteCell(rec, cols.description)
			if desc == "" {
				desc = op
			}
			line.Description = ersteSpace(desc)
		} else {
			// "Operacja" holds counterparty on the first line and the description below.
			if op == "" {
				op = ersteCell(rec, cols.description)
			}
			parts := strings.SplitN(strings.ReplaceAll(op, "\r", ""), "\n", 2)
			line.Counterparty = ersteSpace(parts[0])
			if len(parts) == 2 {
				line.Description = ersteSpace(parts[1])
			}
			if cols.description >= 0 && cols.op >= 0 {
				line.Description = ersteSpace(strings.TrimSpace(line.Description + " " + ersteCell(rec, cols.description)))
			}
		}
		st.Lines = append(st.Lines, line)
	}
	if len(st.Lines) == 0 {
		return st, fmt.Errorf("%w: no transactions found", errErsteFormat)
	}
	// Newest line: latest date; on the same day the first row when the file is newest-first.
	first, last := st.Lines[0], st.Lines[len(st.Lines)-1]
	newestFirst := !first.BookedOn.Before(last.BookedOn)
	newest := first
	if !newestFirst {
		newest = last
	}
	from, to := first.BookedOn, first.BookedOn
	for _, l := range st.Lines {
		if l.BookedOn.Before(from) {
			from = l.BookedOn
		}
		if l.BookedOn.After(to) {
			to = l.BookedOn
		}
	}
	st.PeriodFrom, st.PeriodTo = &from, &to
	if newest.BalanceAfter != nil {
		b, d := *newest.BalanceAfter, newest.BookedOn
		st.StatementBalance, st.StatementDate = &b, &d
	}
	return st, nil
}

// ersteFingerprints: hash(account, date, amount, counterparty, description, balance after) plus the
// occurrence number of identical lines, so two equal coffees on one day without a balance stay apart
// and a re-imported statement maps to the same fingerprints.
func ersteFingerprints(accountID string, lines []ersteLine) []string {
	seen := map[string]int{}
	out := make([]string, len(lines))
	// Count occurrences in chronological order so overlapping statements agree.
	order := make([]int, len(lines))
	for i := range lines {
		order[i] = i
	}
	if len(lines) > 1 && lines[0].BookedOn.After(lines[len(lines)-1].BookedOn) {
		for i := range order {
			order[i] = len(lines) - 1 - i
		}
	}
	for _, i := range order {
		l := lines[i]
		bal := ""
		if l.BalanceAfter != nil {
			bal = strconv.FormatInt(*l.BalanceAfter, 10)
		}
		base := strings.Join([]string{accountID, l.BookedOn.Format("2006-01-02"), strconv.FormatInt(l.AmountGrosze, 10),
			ersteFold(l.Counterparty), ersteFold(l.Description), bal}, "|")
		seen[base]++
		sum := sha256.Sum256([]byte(base + "|" + strconv.Itoa(seen[base])))
		out[i] = hex.EncodeToString(sum[:])
	}
	return out
}
