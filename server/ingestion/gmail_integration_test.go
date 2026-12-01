//go:build integration

package ingestion

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"fintrack/server/util"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type gmailTransport func(*http.Request) (*http.Response, error)

func (f gmailTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGmailConsentCursorAndDeduplication(t *testing.T) {
	const fixtureURL = "postgres://fintrack:fintrack@127.0.0.1:55432/fintrack?sslmode=disable"
	if os.Getenv("DATABASE_TEST_URL") != fixtureURL {
		t.Fatal("requires disposable fixture URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := sql.Open("pgx", fixtureURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	name := "fintrack_gmail_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.ExecContext(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(`DROP DATABASE "` + name + `" WITH (FORCE)`) }()
	if err = util.InitDB(ctx, strings.Replace(fixtureURL, "/fintrack?", "/"+name+"?", 1)); err != nil {
		t.Fatal(err)
	}
	defer util.CloseDB()
	if err = util.EnsureLedger(ctx, "VND"); err != nil {
		t.Fatal(err)
	}
	g, err := NewGmail("test-client", "synthetic-secret", "https://app.example.test/api/ingestion/gmail/callback", strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	const refresh = "synthetic-refresh-token"
	const bankBody = "Techcombank TK **1234 | -45,000 VND | 2026-02-14T12:15:00+07:00 | REF TCB2514 | EXTERNAL | Synthetic Cafe"
	tokenExchanges, bodyReads := 0, 0
	g.http.Transport = gmailTransport(func(r *http.Request) (*http.Response, error) {
		write := func(status int, v any) (*http.Response, error) {
			b, _ := json.Marshal(v)
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
		}
		switch {
		case r.URL.String() == googleToken:
			if r.ParseForm() != nil {
				t.Fatal("bad OAuth form")
			}
			if r.FormValue("grant_type") == "authorization_code" {
				tokenExchanges++
				if r.FormValue("code") != "test-code" || len(r.FormValue("code_verifier")) != 43 {
					t.Fatal("missing PKCE or authorization code")
				}
				return write(200, map[string]string{"access_token": "fake-access", "refresh_token": refresh, "scope": gmailScope})
			}
			if r.FormValue("refresh_token") != refresh {
				t.Fatal("refresh token did not round-trip through encryption")
			}
			return write(200, map[string]string{"access_token": "fake-access", "scope": gmailScope})
		case r.URL.Path == "/gmail/v1/users/me/profile":
			history := "101"
			if bodyReads >= 2 {
				history = "105"
			}
			return write(200, map[string]string{"emailAddress": "customer@example.test", "historyId": history})
		case r.URL.Path == "/gmail/v1/users/me/history":
			switch r.URL.Query().Get("startHistoryId") {
			case "101":
				if r.URL.Query().Get("pageToken") == "" {
					return write(200, map[string]any{"historyId": "104", "nextPageToken": "page-2", "history": []any{
						map[string]any{"messagesAdded": []any{map[string]any{"message": map[string]string{"id": "bank"}}, map[string]any{"message": map[string]string{"id": "wrong"}}}},
					}})
				}
				return write(200, map[string]any{"historyId": "104", "history": []any{
					map[string]any{"messagesAdded": []any{map[string]any{"message": map[string]string{"id": "bank"}}}},
				}})
			case "104":
				return write(404, map[string]string{})
			default:
				t.Fatal("unexpected starting history ID")
			}
		case r.URL.Path == "/gmail/v1/users/me/messages":
			if !strings.Contains(r.URL.Query().Get("q"), "from:alerts@bank.example.test") {
				t.Fatal("missing recovery sender filter")
			}
			return write(200, map[string]any{"messages": []any{map[string]string{"id": "bank"}}})
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			verdict := "mx.google.com; dmarc=pass header.from=bank.example.test"
			if strings.HasSuffix(r.URL.Path, "/wrong") {
				verdict = "mx.google.com; dmarc=fail header.from=bank.example.test"
			}
			headers := []gmailHeader{
				{Name: "Received", Value: "from mail.bank.example.test by mx.google.com with ESMTPS; Tue, 14 Feb"},
				{Name: "Authentication-Results", Value: verdict},
				{Name: "From", Value: "Synthetic Bank <alerts@bank.example.test>"},
				{Name: "Subject", Value: "Techcombank transaction alert"},
			}
			root := map[string]any{"headers": headers}
			if r.URL.Query().Get("format") == "full" {
				if strings.HasSuffix(r.URL.Path, "/wrong") {
					t.Fatal("fetched body before authenticating sender")
				}
				bodyReads++
				root["mimeType"] = "text/plain"
				root["body"] = map[string]string{"data": base64.RawURLEncoding.EncodeToString([]byte(bankBody))}
			}
			return write(200, map[string]any{"payload": root})
		}
		t.Fatalf("unexpected Gmail API request %s", r.URL.Path)
		return nil, nil
	})
	r := gin.New()
	r.POST("/connect", func(c *gin.Context) {
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), util.UserIdKey, "tenant-gmail"))
		g.authorize(c)
	})
	r.GET("/callback", g.callback)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	if got := request("POST", "/connect", `{"consent":false}`).Code; got != 400 {
		t.Fatalf("accepted missing consent: %d", got)
	}
	res := request("POST", "/connect", `{"consent":true}`)
	if res.Code != 200 {
		t.Fatalf("consent request failed: %d", res.Code)
	}
	var started struct{ ID, URL string }
	if json.Unmarshal(res.Body.Bytes(), &started) != nil {
		t.Fatal("missing authorization response")
	}
	authURL, _ := url.Parse(started.URL)
	if authURL.Query().Get("scope") != gmailScope || authURL.Query().Get("code_challenge_method") != "S256" {
		t.Fatal("wrong Google consent scope")
	}
	callback := "/callback?code=test-code&state=" + authURL.Query().Get("state")
	if request("GET", callback, "").Code != 200 || request("GET", callback, "").Code != 400 || tokenExchanges != 1 {
		t.Fatal("callback did not consume state exactly once")
	}
	var encrypted string
	if err := util.DB.QueryRow(`SELECT encode(credentials,'hex') FROM email_connections WHERE id=$1`, started.ID).Scan(&encrypted); err != nil ||
		strings.Contains(encrypted, hex.EncodeToString([]byte(refresh))) {
		t.Fatal("opaque credentials were not persisted safely")
	}
	const account = "aaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err = util.DB.Exec(`INSERT INTO financial_accounts(id,owner,kind,currency,opening_balance_micros,balance_micros,name)
        VALUES($1,'tenant-gmail','account','VND',0,0,'Synthetic bank')`, account); err != nil {
		t.Fatal(err)
	}
	if _, err = util.DB.Exec(`INSERT INTO account_ingestion_channels(owner,account_id,currency,kind,provider,account_suffix,email_id,sender)
        VALUES('tenant-gmail',$1,'VND','email','techcombank','1234',$2,'alerts@bank.example.test')`, account, started.ID); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []struct{ history, page, recovery string }{
		{"101", "page-2", ""}, {"104", "", ""}, {"104", "", "105"}, {"105", "", ""},
	} {
		if _, err = util.DB.Exec(`UPDATE email_connections SET next_poll_at=now() WHERE id=$1`, started.ID); err != nil {
			t.Fatal(err)
		}
		if worked, err := g.pollNext(ctx); err != nil || !worked {
			t.Fatalf("poll failed: %v", err)
		}
		var history, page, recovery string
		if err = util.DB.QueryRow(`SELECT history_id,page_token,recovery_history_id FROM email_connections WHERE id=$1`, started.ID).Scan(&history, &page, &recovery); err != nil ||
			history != expected.history || page != expected.page || recovery != expected.recovery {
			t.Fatalf("wrong durable state: %q %q %q %v", history, page, recovery, err)
		}
	}
	var count int
	if err = util.DB.QueryRow(`SELECT count(*) FROM ingestion_events WHERE owner='tenant-gmail'`).Scan(&count); err != nil || count != 1 || bodyReads != 3 {
		t.Fatalf("Gmail replay was not deduplicated: %d, %d, %v", count, bodyReads, err)
	}
	if worked, err := ProcessNext(ctx, "VND"); err != nil || !worked {
		t.Fatalf("email did not reach the ledger: %v", err)
	}
	if err = util.DB.QueryRow(`SELECT count(*) FROM transactions WHERE creator='tenant-gmail' AND amount_micros=45000000000`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("wrong ledger amount after Gmail: %d %v", count, err)
	}
}
