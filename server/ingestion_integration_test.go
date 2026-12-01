//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"fintrack/server/ingestion"
	"fintrack/server/model"
	"fintrack/server/money"
	"fintrack/server/util"
)

type shortcutChannel struct{ ID, Token string }

func makeChannel(t *testing.T, app *ledgerContractApp, account, provider, suffix string) shortcutChannel {
	body := app.requireStatus("POST", "/api/ingestion/accounts/"+account+"/channels", "alpha",
		map[string]string{"kind": "notification", "provider": provider, "suffix": suffix, "deviceName": "CI phone"}, "", 201)
	var c shortcutChannel
	if err := json.Unmarshal(body, &c); err != nil || c.ID == "" || len(c.Token) != 64 {
		t.Fatalf("invalid setup response: %v", err)
	}
	return c
}
func intake(t *testing.T, c shortcutChannel, key, body string, test bool) bool {
	t.Helper()
	sum := sha256.Sum256([]byte(c.Token))
	value, _ := json.Marshal(map[string]any{"body": body, "owner": "owner-b", "test": test})
	var accepted bool
	if err := util.DB.QueryRow(`SELECT enqueue_bank_notification($1,$2,$3,$4,$5)`,
		hex.EncodeToString(sum[:]), c.ID, key, value, test).Scan(&accepted); err != nil {
		t.Fatal(err)
	}
	return accepted
}
func drainIngestion(t *testing.T, n int) {
	t.Helper()
	results := make(chan error, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			for {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				worked, err := ingestion.ProcessNext(ctx, "VND")
				cancel()
				if err != nil || !worked {
					results <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
}
func ingestionRows(t *testing.T, app *ledgerContractApp, token string) []model.Transaction {
	t.Helper()
	content := app.requireStatus("GET", "/api/transactions/get-since/1970-01-01T00%3A00%3A00Z", token, nil, "", 200)
	var out []model.Transaction
	for _, line := range bytes.Split(content, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var v model.Transaction
		if err := json.Unmarshal(line, &v); err != nil {
			t.Fatal(err)
		}
		if !v.ID.IsZero() {
			out = append(out, v)
		}
	}
	return out
}

func TestIngestionLedgersAndFeedback(t *testing.T) {
	app := ledgerAppCurrency(t, "VND")
	bank := app.create("/api/accounts/add", "alpha", map[string]string{"name": "Synthetic bank", "balance": "1000000"}, "")
	card := app.create("/api/accounts/add", "alpha", map[string]string{"name": "Synthetic card", "balance": "0"}, "")
	other := app.create("/api/accounts/add", "alpha", map[string]string{"name": "Supporting account", "balance": "0"}, "")
	expense := app.create("/api/categories/add", "alpha", map[string]string{"type": "expense", "name": "Meals", "budget": "0"}, "")
	b := makeChannel(t, app, bank, "techcombank", "1234")
	c := makeChannel(t, app, card, "cake", "5678")
	o := makeChannel(t, app, other, "techcombank", "2222")
	wrong := b
	wrong.Token = strings.Repeat("0", 64)
	if intake(t, wrong, "bad", "malformed", false) || !intake(t, b, "probe", "", true) {
		t.Fatal("token or delivery verification failed")
	}
	verification := app.requireStatus("GET", "/api/ingestion/accounts/"+bank, "alpha", nil, "", 200)
	if !bytes.Contains(verification, []byte(`"status": "connected"`)) {
		t.Fatalf("missing verification: %s", verification)
	}
	app.requireStatus("GET", "/api/ingestion/accounts/"+bank, "beta", nil, "", 404)
	at := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	tech := func(last4, sign, amount, ref, purpose, merchant string) string {
		return fmt.Sprintf("Techcombank TK **%s | %s%s VND | %s | REF %s | %s | %s", last4, sign, amount, at, ref, purpose, merchant)
	}
	body := tech("1234", "-", "125,000", "TX1111", "EXTERNAL", "Synthetic Cafe | lunch")
	for _, delivery := range []string{"one", "one", "alternate-retry"} {
		if !intake(t, b, delivery, body, false) {
			t.Fatal("enqueue failed")
		}
	}
	// Copy the same bank alert into an authorized email channel to exercise
	// cross-channel business-key deduplication after independent delivery IDs.
	var email, emailChannelID string
	if err := util.DB.QueryRow(`INSERT INTO email_connections(owner,status) VALUES('owner-a','connected') RETURNING id`).Scan(&email); err != nil {
		t.Fatal(err)
	}
	channel := app.requireStatus("POST", "/api/ingestion/accounts/"+bank+"/channels", "alpha",
		map[string]string{"kind": "email", "provider": "techcombank", "suffix": "1234", "emailId": email, "sender": "alerts@bank.example.test"}, "", 201)
	var ec shortcutChannel
	if err := json.Unmarshal(channel, &ec); err != nil {
		t.Fatal(err)
	}
	emailChannelID = ec.ID
	if _, err := util.DB.Exec(`INSERT INTO ingestion_events(owner,channel_id,delivery_key,payload)
       VALUES('owner-a',$1,'mail-message',jsonb_build_object('body',$2::text))`, emailChannelID, body); err != nil {
		t.Fatal(err)
	}
	drainIngestion(t, 6)
	rows := ingestionRows(t, app, "alpha")
	if len(rows) != 1 || rows[0].Amount != money.Must("125000") || rows[0].Ingestion == nil || !rows[0].Ingestion.NeedsReview {
		t.Fatalf("bad baseline or duplicate: %+v", rows)
	}
	if got := ingestionRows(t, app, "beta"); len(got) != 0 {
		t.Fatal("cross-tenant transaction leak")
	}
	old := rows[0]
	change := map[string]any{"currency": "VND", "type": "expense", "amount": "125000", "dateTime": old.DateTime.Format(time.RFC3339),
		"sourceAccount": bank, "destinationAccount": "000000000000000000000000", "category": expense, "detail": "Lunch"}
	changeRaw, _ := json.Marshal(change)
	edit := func(version string, want int) {
		req, _ := http.NewRequest("PUT", app.server.URL+"/api/transactions/update/"+old.ID.Hex(), bytes.NewReader(changeRaw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer alpha")
		req.Header.Set("If-Match", `"`+version+`"`)
		result, err := app.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = result.Body.Close()
		if result.StatusCode != want {
			t.Fatalf("edit got %d, want %d", result.StatusCode, want)
		}
	}
	edit(old.LastUpdate.Format(time.RFC3339Nano), 200)
	edit(old.LastUpdate.Format(time.RFC3339Nano), 412)
	if !intake(t, b, "next", tech("1234", "-", "135000", "TX2222", "EXTERNAL", "Synthetic Cafe | lunch"), false) {
		t.Fatal("enqueue refused")
	}
	drainIngestion(t, 3)
	rows = ingestionRows(t, app, "alpha")
	if len(rows) != 2 {
		t.Fatalf("expected two records, got %d", len(rows))
	}
	for _, r := range rows {
		if r.DetailValue() != "Lunch" || r.Category.Hex() != expense || r.Ingestion.NeedsReview {
			t.Fatalf("missing corrected labels: %+v", r)
		}
		if r.ID != old.ID && r.Ingestion.CategoryConfidence < 0.72 {
			t.Fatalf("prediction did not improve: %+v", r.Ingestion)
		}
	}
	if !intake(t, c, "purchase", fmt.Sprintf("Cake credit card **5678: purchase 45,000 VND at Synthetic Cafe | %s | REF CAKE1111", at), false) ||
		!intake(t, b, "repayment", tech("1234", "-", "45000", "REPAY111", "CARD_REPAYMENT cake:5678", "Synthetic repayment"), false) ||
		!intake(t, b, "funding", tech("1234", "-", "50000", "FUN1111", "FUNDING techcombank:2222", "Synthetic funding"), false) ||
		!intake(t, o, "other-side", tech("2222", "+", "50000", "FUN1111", "INTERNAL techcombank:1234", "Synthetic funding"), false) ||
		!intake(t, b, "uncertain", tech("1234", "-", "50000", "LOST111", "CARD_REPAYMENT", "Unknown card"), false) ||
		!intake(t, b, "unknown", "Synthetic unsupported bank alert", false) {
		t.Fatal("enqueue refused")
	}
	drainIngestion(t, 6)
	rows = ingestionRows(t, app, "alpha")
	types := map[string]int{}
	for _, row := range rows {
		types[row.Type]++
	}
	if types["expense"] != 3 || types["transfer"] != 2 || types["income"] != 0 {
		t.Fatalf("wrong accounting: %+v", types)
	}
	for id, want := range map[string]money.Amount{bank: money.Must("645000"), card: 0, other: money.Must("50000")} {
		var got int64
		if err := util.DB.QueryRow(`SELECT balance_micros FROM financial_accounts WHERE id=$1`, id).Scan(&got); err != nil || got != int64(want) {
			t.Fatalf("wrong reconciled balance: %d expected %d: %v", got, want, err)
		}
	}
	review := app.requireStatus("GET", "/api/ingestion/review", "alpha", nil, "", 200)
	if !bytes.Contains(review, []byte("uncertain_transfer")) || !bytes.Contains(review, []byte("unknown_format")) {
		t.Fatalf("review missing: %s", review)
	}
	if strings.TrimSpace(string(app.requireStatus("GET", "/api/ingestion/review", "beta", nil, "", 200))) != "[]" {
		t.Fatal("cross-tenant inbox leak")
	}
	var device string
	if err := util.DB.QueryRow(`SELECT device_id FROM account_ingestion_channels WHERE id=$1`, b.ID).Scan(&device); err != nil {
		t.Fatal(err)
	}
	app.requireStatus("DELETE", "/api/ingestion/devices/"+device, "beta", nil, "", 404)
	app.requireStatus("DELETE", "/api/ingestion/devices/"+device, "alpha", nil, "", 204)
	if intake(t, b, "revoked", body, false) {
		t.Fatal("accepted revoked token")
	}
}

func TestIngestionCrashBeforeCompletionRollsBackPosting(t *testing.T) {
	app := ledgerAppCurrency(t, "VND")
	id := app.create("/api/accounts/add", "alpha", map[string]string{"name": "Synthetic bank", "balance": "100"}, "")
	edge := makeChannel(t, app, id, "techcombank", "1234")
	at := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if !intake(t, edge, "crash", "Techcombank TK **1234 | +10 VND | "+at+" | REF CRASH111 | EXTERNAL | Synthetic bank", false) {
		t.Fatal("enqueue failed")
	}
	if _, err := util.DB.Exec(`CREATE FUNCTION test_abort_completion() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN RAISE EXCEPTION 'synthetic failure before commit'; END $$;
        CREATE TRIGGER test_abort_completion BEFORE UPDATE ON ingestion_events FOR EACH ROW EXECUTE FUNCTION test_abort_completion()`); err != nil {
		t.Fatal(err)
	}
	if _, err := ingestion.ProcessNext(context.Background(), "VND"); err == nil {
		t.Fatal("completion should have failed")
	}
	if len(ingestionRows(t, app, "alpha")) != 0 {
		t.Fatal("posting survived a failed completion")
	}
	if _, err := util.DB.Exec(`DROP TRIGGER test_abort_completion ON ingestion_events`); err != nil {
		t.Fatal(err)
	}
	drainIngestion(t, 4)
	if len(ingestionRows(t, app, "alpha")) != 1 {
		t.Fatal("retry did not post exactly once")
	}
}
