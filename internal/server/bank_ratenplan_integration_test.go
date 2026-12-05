package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/bankimport"
	"github.com/d0linger/treckrr/internal/store"
)

// postMultipart uploads one file through the real handler, with the CSRF token
// as a form field (the middleware reads it from the multipart body too).
func (e *itEnv) postMultipart(path, filename string, content []byte) string {
	e.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("csrf_token", e.csrf("/"))
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		e.t.Fatal(err)
	}
	_, _ = fw.Write(content)
	_ = mw.Close()
	resp, err := e.client.Post(e.srv.URL+path, mw.FormDataContentType(), &buf)
	if err != nil {
		e.t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		e.t.Fatalf("POST %s -> %d", path, resp.StatusCode)
	}
	return string(b)
}

// The bank import gained IBAN matching, manual assignment and camt.054 batch
// splitting (Ausbaukarte 44-46). One statement exercises all three paths:
// reference match, IBAN fallback, and a hand-assigned credit — booked with
// method and invoice link, and de-duplicated on a re-commit.
// TestBankImportMatchingIntegration exercises reference, IBAN, manual matching,
// bounded notes, and import de-duplication through the real handlers.
func TestBankImportMatchingIntegration(t *testing.T) {
	e := newItEnv(t)
	nid, yid := e.neighborID, e.yearID64

	// Booking (2 h × 46 = 92,00) and a frozen invoice as the match target.
	e.post("/entries", url.Values{
		"year_id": {itoa64(yid)}, "neighbor_id": {itoa64(nid)},
		"gespann_id": {itoa64(e.gespannID)}, "entry_date": {"2026-05-10"},
		"hours": {"2"}, "unit": {"h"},
	})
	e.postIssue(nid, url.Values{"year_id": {itoa64(yid)}})
	iv, err := e.st.GetInvoice(e.ctx, yid, nid)
	if err != nil {
		t.Fatalf("invoice: %v", err)
	}

	// Store the payer IBAN on the neighbor — lower case and spaced, so the
	// normalization in the update handler is exercised too.
	e.post(fmt.Sprintf("/neighbors/%d/update", nid), url.Values{
		"name": {"IT-Nachbar " + e.uname}, "note": {""},
		"address": {"Feldweg 1, 4710 Testdorf"}, "tax_id": {""}, "email": {""},
		"iban": {"at61 1904 3002 3457 3201"},
	})
	n, err := e.st.GetNeighbor(e.ctx, nid)
	if err != nil || n == nil {
		t.Fatalf("get neighbor: %v (%v)", err, n)
	}
	if n.IBAN != "AT611904300234573201" {
		t.Fatalf("IBAN not normalized/stored: %q", n.IBAN)
	}

	// camt.054: one Sammler entry that must split (reference match + IBAN match)
	// plus one credit that matches nothing. The nonce keeps every de-dup hash
	// unique across test runs against the shared database.
	nonce := fmt.Sprintf("RUN%d", time.Now().UnixNano())
	longReferenceTail := strings.Repeat("\u00e4", maxNoteLen+100)
	statement := fmt.Sprintf(`<?xml version="1.0"?>
<Document xmlns="urn:iso:std:iso:20022:tech:xsd:camt.054.001.02">
 <BkToCstmrDbtCdtNtfctn><Ntfctn>
  <Ntry>
    <Amt Ccy="EUR">70.00</Amt><CdtDbtInd>CRDT</CdtDbtInd>
    <AcctSvcrRef>IT-%s-%s</AcctSvcrRef>
    <BookgDt><Dt>2026-05-11</Dt></BookgDt>
    <NtryDtls>
      <TxDtls>
        <Amt Ccy="EUR">40.00</Amt>
        <RmtInf><Ustrd>Zahlung %s %s %s</Ustrd></RmtInf>
      </TxDtls>
      <TxDtls>
        <Amt Ccy="EUR">30.00</Amt>
        <RmtInf><Ustrd>Danke %s</Ustrd></RmtInf>
        <RltdPties><Dbtr><Nm>IT-Zahler</Nm></Dbtr><DbtrAcct><Id><IBAN>AT611904300234573201</IBAN></Id></DbtrAcct></RltdPties>
      </TxDtls>
    </NtryDtls>
  </Ntry>
  <Ntry>
    <Amt Ccy="EUR">22.00</Amt><CdtDbtInd>CRDT</CdtDbtInd>
    <BookgDt><Dt>2026-05-12</Dt></BookgDt>
    <NtryDtls><TxDtls><RmtInf><Ustrd>Blumen %s</Ustrd></RmtInf></TxDtls></NtryDtls>
  </Ntry>
 </Ntfctn></BkToCstmrDbtCdtNtfctn>
</Document>`, e.uname, nonce, iv.PaymentReference, nonce, longReferenceTail, nonce, nonce)

	// The imported hashes are not covered by the name-prefix purge (they carry
	// no neighbor link) — clean them up explicitly.
	txns, err := bankimport.Parse([]byte(statement))
	if err != nil || len(txns) != 3 {
		t.Fatalf("statement must parse into 3 credits: %v (%d)", err, len(txns))
	}
	t.Cleanup(func() {
		for _, txn := range txns {
			_, _ = e.pool.ExecContext(e.ctx, `DELETE FROM payment_imports WHERE hash=$1`, txn.Hash)
		}
	})
	var unmatchedHash string
	for _, txn := range txns {
		if txn.Amount.StringFixed(2) == "22.00" {
			unmatchedHash = txn.Hash
		}
	}

	// Preview: reference + IBAN matched, the third row offers manual assignment.
	page := e.postMultipart("/payments/import/preview", "statement.xml", []byte(statement))
	if !strings.Contains(page, "per IBAN") {
		t.Errorf("preview does not show the IBAN-matched row")
	}
	if !strings.Contains(page, "assign_"+unmatchedHash) {
		t.Errorf("preview offers no manual assignment for the unmatched credit")
	}
	if strings.Contains(page, "keine Rechnung gefunden") {
		t.Errorf("unmatched row shows the dead-end tag although assignment is possible")
	}

	// Commit with the manual assignment; all three credits must book.
	done := e.post("/payments/import", url.Values{
		"upload_token":            {extractValue(t, page, "upload_token")},
		"assign_" + unmatchedHash: {itoa64(iv.ID)},
	})
	if !strings.Contains(done, "Ergebnisbericht herunterladen") {
		t.Error("completed import did not open its durable result page")
	}
	allocationLink := fmt.Sprintf("/neighbors/%d?year=%d&amp;view=payments", nid, yid)
	if !strings.Contains(done, allocationLink) {
		t.Fatalf("import result lacks current payment-allocation link %q", allocationLink)
	}
	pays, err := e.st.ListPayments(e.ctx, yid, nid)
	if err != nil || len(pays) != 3 {
		t.Fatalf("payments after import: %v (n=%d, want 3)", err, len(pays))
	}
	longNotePrefix := "Bank-Import: Zahlung " + iv.PaymentReference + " " + nonce + " "
	longNoteFound := false
	var batchID int64
	for _, p := range pays {
		if p.ImportBatchID == nil {
			t.Errorf("imported payment %d has no batch provenance", p.ID)
		} else if batchID == 0 {
			batchID = *p.ImportBatchID
		} else if *p.ImportBatchID != batchID {
			t.Errorf("one statement produced multiple batches: %d and %d", batchID, *p.ImportBatchID)
		}
		if p.Method != "überweisung" {
			t.Errorf("imported payment has method %q, want überweisung", p.Method)
		}
		if p.InvoiceID == nil || p.InvoiceNumber != iv.Number {
			t.Errorf("imported payment not linked to %s: %v/%q", iv.Number, p.InvoiceID, p.InvoiceNumber)
		}
		if got := utf8.RuneCountInString(p.Note); got > maxNoteLen {
			t.Errorf("imported payment note has %d runes, want at most %d", got, maxNoteLen)
		}
		if strings.HasPrefix(p.Note, longNotePrefix) {
			longNoteFound = true
			if got := utf8.RuneCountInString(p.Note); got != maxNoteLen {
				t.Errorf("long imported payment note has %d runes, want %d", got, maxNoteLen)
			}
			if !utf8.ValidString(p.Note) {
				t.Errorf("long imported payment note is invalid UTF-8: %q", p.Note)
			}
		}
	}
	if !longNoteFound {
		t.Errorf("long imported payment note with prefix %q not found", longNotePrefix)
	}
	batch, importRows, err := e.st.GetPaymentImportBatch(e.ctx, batchID)
	if err != nil || len(importRows) != 3 || batch.BookedRows != 3 {
		t.Fatalf("import journal = batch %+v, rows %d, err %v", batch, len(importRows), err)
	}
	report := e.get(fmt.Sprintf("/payments/import/batches/%d/report.csv", batchID))
	if !strings.Contains(report, "Quell-Fingerabdruck") || !strings.Contains(report, "verbucht") {
		t.Error("downloadable import report is missing provenance or outcomes")
	}

	// Re-committing the same statement must book nothing (hash de-dup).
	e.post("/payments/import", url.Values{
		"upload_token":            {extractValue(t, page, "upload_token")},
		"assign_" + unmatchedHash: {itoa64(iv.ID)},
	})
	if pays, _ = e.st.ListPayments(e.ctx, yid, nid); len(pays) != 3 {
		t.Errorf("re-commit booked again: %d payments", len(pays))
	}

	// Corrections are equal counter-entries. The original row stays immutable
	// and the batch journal records the reversal.
	preservedFinished := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE payment_import_batches SET status='failed', finished_at=$2 WHERE id=$1`, batchID, preservedFinished); err != nil {
		t.Fatalf("prepare terminal batch state: %v", err)
	}
	corrected := e.post(fmt.Sprintf("/payments/import/rows/%d/reverse", importRows[0].ID), url.Values{})
	if !strings.Contains(corrected, "korrigiert") {
		t.Error("batch detail does not show the corrected outcome")
	}
	pays, err = e.st.ListPayments(e.ctx, yid, nid)
	if err != nil || len(pays) != 4 {
		t.Fatalf("payments after counter-entry: %v (n=%d, want 4)", err, len(pays))
	}
	var reversalFound bool
	for _, p := range pays {
		if p.Reversal && p.Amount.Equal(importRows[0].Amount.Neg()) {
			reversalFound = true
		}
	}
	if !reversalFound {
		t.Error("equal negative counter-entry is missing")
	}
	batch, _, err = e.st.GetPaymentImportBatch(e.ctx, batchID)
	if err != nil {
		t.Fatalf("batch after reversal: %v", err)
	}
	if batch.Status != "failed" || batch.FinishedAt == nil || !batch.FinishedAt.Equal(preservedFinished) || batch.ReversedRows != 1 {
		t.Errorf("reversal changed terminal batch metadata: %+v", batch)
	}
	if changed, err := e.st.DeletePayment(e.ctx, importRows[0].PaymentID); changed || !errors.Is(err, store.ErrImportedPaymentImmutable) {
		t.Errorf("imported original can be deleted: changed=%v err=%v", changed, err)
	}

	if err := e.st.AnonymizeNeighbor(e.ctx, nid); err != nil {
		t.Fatal(err)
	}
	page = e.postMultipart("/payments/import/preview", "again.xml", []byte(statement))
	e.post("/payments/import", url.Values{"upload_token": {extractValue(t, page, "upload_token")}})
	var duplicateBatch int64
	if err := e.pool.QueryRowContext(e.ctx, `SELECT batch_id FROM payment_import_rows WHERE transaction_hash=$1
		AND status='duplicate' AND neighbor_id IS NULL ORDER BY id DESC LIMIT 1`, unmatchedHash).Scan(&duplicateBatch); err != nil {
		t.Fatal(err)
	}
	_, duplicateRows, err := e.st.GetPaymentImportBatch(e.ctx, duplicateBatch)
	if err != nil || len(duplicateRows) != 3 {
		t.Fatalf("duplicate batch: %v, %v", duplicateRows, err)
	}
	for _, row := range duplicateRows {
		if row.Status != store.PaymentImportDuplicate || row.Reference != "" || row.PayerName != "" || row.PayerIBAN != "" {
			t.Fatalf("duplicate retained payer details: %+v", row)
		}
	}
	var retained int
	if err := e.pool.QueryRowContext(e.ctx, `SELECT count(*) FROM payment_import_rows WHERE batch_id=$1
		AND (reference<>'' OR payer_name<>'' OR payer_iban<>'')`, duplicateBatch).Scan(&retained); err != nil || retained != 0 {
		t.Fatalf("durable duplicate rows retain private fields: %d, %v", retained, err)
	}
	// Historical versions persisted this duplicate with no subject ID.
	if _, err := e.pool.ExecContext(e.ctx, `UPDATE payment_import_rows SET payer_name='IT-Zahler'
		WHERE batch_id=$1 AND transaction_hash=$2`, duplicateBatch, unmatchedHash); err != nil {
		t.Fatal(err)
	}
	report = e.get(fmt.Sprintf("/payments/import/batches/%d/report.csv", duplicateBatch))
	if strings.Contains(report, nonce) || strings.Contains(report, n.IBAN) || strings.Contains(report, "IT-Zahler") {
		t.Fatal("duplicate CSV report reintroduced payer details")
	}
	if err := e.st.AnonymizeNeighbor(e.ctx, nid); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRowContext(e.ctx, `SELECT count(*) FROM payment_import_rows WHERE batch_id=$1
		AND payer_name<>''`, duplicateBatch).Scan(&retained); err != nil || retained != 0 {
		t.Fatalf("erasure left old duplicate details in storage: %d, %v", retained, err)
	}
}

func TestForeignCurrencyCSVRejectedAtPreviewAndCommitIntegration(t *testing.T) {
	e := newItEnv(t)
	raw := []byte("Betrag;Referenz;Währung\n42;" + e.uname + ";EUR\n10;" + e.uname + ";USD\n")
	page := e.postMultipart("/payments/import/preview", "mixed.csv", raw)
	if !strings.Contains(page, "CSV-Datenzeile 2") || strings.Contains(page, `name="upload_token"`) {
		t.Fatal("mixed currency preview should reject the entire upload")
	}
	var uid int64
	if err := e.pool.QueryRowContext(e.ctx, "SELECT id FROM users WHERE username=$1", e.uname).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	// A token issued by a previous binary must pass the same parser at commit.
	token, err := e.st.SaveImportUpload(e.ctx, store.ImportUploadPayment, uid, 0, raw)
	if err != nil {
		t.Fatal(err)
	}
	page = e.post("/payments/import", url.Values{"upload_token": {token}})
	var batches int
	if err := e.pool.QueryRowContext(e.ctx, "SELECT count(*) FROM payment_import_batches WHERE uploaded_by=$1", uid).Scan(&batches); err != nil ||
		batches != 0 || !strings.Contains(page, "CSV-Datenzeile 2") {
		t.Fatalf("mixed currency commit: batches=%d err=%v", batches, err)
	}
}

func TestRecoveredPaymentImportResponseIntegration(t *testing.T) {
	e := newItEnv(t)
	s := &Server{store: e.st}
	credit := paymentImportRow{
		Txn:     bankimport.Txn{Hash: "recovery-" + e.uname, Amount: decimal.NewFromInt(10)},
		Matched: true, NeighborID: e.neighborID, YearID: e.yearID64,
	}
	batch, ids, err := e.st.CreatePaymentImportBatch(e.ctx, 0, strings.Repeat("a", 64), []store.PaymentImportRowInput{{
		RowNo: 1, TransactionHash: credit.Txn.Hash, Amount: credit.Txn.Amount, Status: store.PaymentImportPending,
		NeighborID: e.neighborID, YearID: e.yearID64,
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.ExecContext(e.ctx, "DELETE FROM payment_import_rows WHERE batch_id=$1", batch)
		_, _ = e.pool.ExecContext(e.ctx, "DELETE FROM payment_import_batches WHERE id=$1", batch)
	})
	if err := e.st.FinishPaymentImportBatch(e.ctx, batch, true); err != nil {
		t.Fatal(err)
	}
	target := "/payments/import/batches/" + itoa64(batch)
	unbookable := credit
	unbookable.YearID = -1
	for _, tc := range []struct {
		name string
		rows []paymentImportRow
	}{
		{"before booking", []paymentImportRow{credit}},
		{"before recording a skip", []paymentImportRow{unbookable}},
		{"before finalization", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/payments/import", nil)
			s.commitPaymentImportBatch(w, r, batch, ids, tc.rows)
			if w.Code != http.StatusSeeOther || w.Header().Get("Location") != target {
				t.Fatalf("recovered batch response = %d, location %q", w.Code, w.Header().Get("Location"))
			}
		})
	}
	invalid := credit
	invalid.Txn.Amount = decimal.Zero
	w := httptest.NewRecorder()
	s.commitPaymentImportBatch(w, httptest.NewRequest(http.MethodPost, "/payments/import", nil), batch, ids, []paymentImportRow{invalid})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("unexpected store failure returned %d", w.Code)
	}
	if page := e.get(target); !strings.Contains(page, "mit Fehler beendet") || !strings.Contains(page, "Import unterbrochen") {
		t.Fatal("redirect target lacks the durable batch and row outcome")
	}
	if pays, err := e.st.ListPayments(e.ctx, e.yearID64, e.neighborID); err != nil || len(pays) != 0 {
		t.Fatalf("resumed batch payments = %v, error %v", pays, err)
	}
}

// The Ratenplan (Ausbaukarte 43) derives installment states from the paid sum:
// past-due and unpaid → überfällig, covered by payments → erledigt.
func TestRatenplanIntegration(t *testing.T) {
	e := newItEnv(t)
	nid, yid := e.neighborID, e.yearID64
	e.post("/entries", url.Values{
		"year_id": {itoa64(yid)}, "neighbor_id": {itoa64(nid)},
		"gespann_id": {itoa64(e.gespannID)}, "entry_date": {"2026-05-15"},
		"hours": {"2"}, "unit": {"h"},
	})

	// Two agreed installments: 50 was due long ago, 42 far in the future.
	e.post(fmt.Sprintf("/neighbors/%d/installments", nid), url.Values{
		"year_id": {itoa64(yid)}, "due_on": {"2026-01-15"}, "amount": {"50"}, "note": {"1. Rate"},
	})
	e.post(fmt.Sprintf("/neighbors/%d/installments", nid), url.Values{
		"year_id": {itoa64(yid)}, "due_on": {"2099-01-15"}, "amount": {"42"},
	})
	pageURL := neighborPaymentsURL(nid, yid)
	page := e.get(pageURL)
	if !strings.Contains(page, ">überfällig<") || !strings.Contains(page, ">offen<") {
		t.Fatalf("expected one overdue and one open installment on the page")
	}

	// Paying the first installment flips it to erledigt; the future one stays open.
	e.post(fmt.Sprintf("/neighbors/%d/payments", nid), url.Values{
		"year_id": {itoa64(yid)}, "amount": {"50"}, "paid_on": {"2026-05-16"},
	})
	page = e.get(pageURL)
	if !strings.Contains(page, ">erledigt<") {
		t.Errorf("paid installment not shown as erledigt")
	}
	if strings.Contains(page, ">überfällig<") {
		t.Errorf("overdue tag still shown although the installment is covered")
	}
	if !strings.Contains(page, ">offen<") {
		t.Errorf("future installment lost its open state")
	}

	// Delete the future installment; one row must remain.
	plans, err := e.st.ListInstallments(e.ctx, yid, nid)
	if err != nil || len(plans) != 2 {
		t.Fatalf("installments: %v (n=%d)", err, len(plans))
	}
	e.post(fmt.Sprintf("/installments/%d/delete", plans[1].ID), url.Values{})
	if plans, _ = e.st.ListInstallments(e.ctx, yid, nid); len(plans) != 1 {
		t.Errorf("delete left %d installments, want 1", len(plans))
	}
}
