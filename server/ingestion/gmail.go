package ingestion

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"fintrack/server/util"
	"github.com/gin-gonic/gin"
)

const (
	gmailScope  = "https://www.googleapis.com/auth/gmail.readonly"
	googleToken = "https://oauth2.googleapis.com/token"
	gmailAPI    = "https://gmail.googleapis.com/gmail/v1/users/me"
)

type Gmail struct {
	clientID, clientSecret, redirect string
	cipher                           cipher.AEAD
	key                              []byte
	http                             *http.Client
}

func NewGmail(id, secret, redirect, encodedKey string) (*Gmail, error) {
	if id == "" && secret == "" && redirect == "" && encodedKey == "" {
		return nil, nil
	}
	key, err := hex.DecodeString(encodedKey)
	callback, urlErr := url.Parse(redirect)
	if err != nil || len(key) != 32 || id == "" || secret == "" || urlErr != nil || callback.User != nil ||
		callback.RawQuery != "" || callback.Fragment != "" || callback.Path != "/api/ingestion/gmail/callback" ||
		!(callback.Scheme == "https" && callback.Hostname() != "" ||
			callback.Scheme == "http" && (callback.Hostname() == "localhost" || callback.Hostname() == "127.0.0.1")) {
		return nil, errors.New("invalid Gmail configuration")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Gmail{clientID: id, clientSecret: secret, redirect: redirect, key: key, cipher: aead,
		http: &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (g *Gmail) verifier(state string) string {
	mac := hmac.New(sha256.New, g.key)
	mac.Write([]byte("gmail-pkce:" + state))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (g *Gmail) authorize(c *gin.Context) {
	var input struct {
		ID      string `json:"id"`
		Consent bool   `json:"consent"`
	}
	if c.ShouldBindJSON(&input) != nil || !input.Consent || (input.ID != "" && !validID(input.ID)) {
		c.JSON(400, gin.H{"error": "Explicit Gmail consent is required"})
		return
	}
	ctx := c.Request.Context()
	state := randomSecret()
	var id string
	var err error
	if input.ID == "" {
		err = util.DB.QueryRowContext(ctx, `INSERT INTO email_connections(owner,oauth_state_hash,oauth_expires_at)
            VALUES($1,$2,now()+interval '10 minutes') RETURNING id`, util.UserID(ctx), digest(state)).Scan(&id)
	} else {
		err = util.DB.QueryRowContext(ctx, `UPDATE email_connections SET oauth_state_hash=$3,oauth_expires_at=now()+interval '10 minutes'
            WHERE owner=$1 AND id=$2 RETURNING id`, util.UserID(ctx), input.ID, digest(state)).Scan(&id)
	}
	if err != nil {
		writeError(c, err)
		return
	}
	challenge := sha256.Sum256([]byte(g.verifier(state)))
	q := url.Values{"client_id": {g.clientID}, "redirect_uri": {g.redirect}, "scope": {gmailScope}, "state": {state},
		"response_type": {"code"}, "access_type": {"offline"}, "prompt": {"consent select_account"},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}}
	c.JSON(200, gin.H{"id": id, "url": "https://accounts.google.com/o/oauth2/v2/auth?" + q.Encode()})
}

type googleTokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Error   string `json:"error"`
	Scope   string `json:"scope"`
}

func (g *Gmail) tokens(ctx context.Context, params url.Values) (googleTokens, error) {
	params.Set("client_id", g.clientID)
	params.Set("client_secret", g.clientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, googleToken, strings.NewReader(params.Encode()))
	if err != nil {
		return googleTokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := g.http.Do(req)
	if err != nil {
		return googleTokens{}, err
	}
	defer res.Body.Close()
	var t googleTokens
	if err := readGoogleJSON(res.Body, 64<<10, &t); err != nil {
		return t, err
	}
	if res.StatusCode != 200 || t.Access == "" {
		if t.Error == "invalid_grant" {
			return t, errReauthorize
		}
		return t, errors.New("gmail token exchange unsuccessful")
	}
	if t.Scope != "" && t.Scope != gmailScope {
		return t, errReauthorize
	}
	return t, nil
}

var errReauthorize = errors.New("gmail reauthorization required")
var errHistoryExpired = errors.New("gmail history expired")
var errPageInvalid = errors.New("gmail page invalid")
var errResponseTooLarge = errors.New("gmail response exceeds limit")
var numericID = regexp.MustCompile(`^[0-9]{1,30}$`)
var gmailMessageID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type gmailProfile struct {
	Address string `json:"emailAddress"`
	History string `json:"historyId"`
}

func (g *Gmail) callback(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	state, code := c.Query("state"), c.Query("code")
	failure := func() { c.String(400, "Gmail connection was not completed. Return to FinTrack and reconnect.") }
	if len(state) != 64 || len(code) == 0 || len(code) > 4096 {
		failure()
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 18*time.Second)
	defer cancel()
	tx, err := util.DB.BeginTx(ctx, nil)
	if err != nil {
		failure()
		return
	}
	defer tx.Rollback()
	var id, owner, mailbox string
	if err = tx.QueryRowContext(ctx, `SELECT id,owner,mailbox FROM email_connections
        WHERE oauth_state_hash=$1 AND oauth_expires_at>now() FOR UPDATE`, digest(state)).Scan(&id, &owner, &mailbox); err != nil {
		failure()
		return
	}
	if _, err = tx.ExecContext(ctx, `UPDATE email_connections SET oauth_state_hash=NULL,oauth_expires_at=NULL WHERE owner=$1 AND id=$2`, owner, id); err != nil {
		failure()
		return
	}
	token, err := g.tokens(ctx, url.Values{"code": {code}, "redirect_uri": {g.redirect}, "code_verifier": {g.verifier(state)}, "grant_type": {"authorization_code"}})
	var profile gmailProfile
	if err == nil {
		err = g.get(ctx, token.Access, "/profile", nil, &profile)
	}
	if err != nil || token.Refresh == "" || token.Scope != gmailScope || !numericID.MatchString(profile.History) ||
		len(profile.Address) > 254 || !strings.Contains(profile.Address, "@") ||
		(mailbox != "" && !strings.EqualFold(profile.Address, mailbox)) {
		_ = tx.Commit()
		failure()
		return
	}
	nonce := make([]byte, g.cipher.NonceSize())
	rand.Read(nonce)
	credentials := g.cipher.Seal(nonce, nonce, []byte(token.Refresh), []byte(owner+":"+id))
	_, err = tx.ExecContext(ctx, `UPDATE email_connections SET credentials=$3,mailbox=$4,
        history_id=CASE WHEN history_id='' THEN $5 ELSE history_id END,
        watermark=CASE WHEN history_id='' THEN now() ELSE watermark END,
        status='connected',error_code='',next_poll_at=now() WHERE owner=$1 AND id=$2`, owner, id, credentials, profile.Address, profile.History)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		failure()
		return
	}
	c.String(200, "Gmail connected. Return to FinTrack, refresh tracking settings, and select this mailbox for an account.")
}

func readGoogleJSON(body io.Reader, limit int64, out any) error {
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(b)) > limit {
		return errResponseTooLarge
	}
	return json.Unmarshal(b, out)
}

func (g *Gmail) get(ctx context.Context, token, path string, q url.Values, out any) error {
	target := gmailAPI + path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := g.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case 200:
		return readGoogleJSON(res.Body, 2<<20, out)
	case 401:
		return errReauthorize
	case 404:
		return errHistoryExpired
	case 400:
		return errPageInvalid
	default:
		return errors.New("gmail request unsuccessful")
	}
}

type mailboxState struct {
	id, owner, history, page, recovery string
	credentials                        []byte
	watermark                          time.Time
}
type emailChannel struct{ id, sender, provider, suffix string }

func (g *Gmail) Run(ctx context.Context) {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		for range 5 {
			batch, cancel := context.WithTimeout(ctx, 40*time.Second)
			worked, err := g.pollNext(batch)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("ingestion_gmail_poll_failed")
			}
			if !worked || err != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (g *Gmail) pollNext(ctx context.Context) (bool, error) {
	tx, err := util.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var m mailboxState
	err = tx.QueryRowContext(ctx, `SELECT ec.id,ec.owner,ec.history_id,ec.page_token,ec.recovery_history_id,ec.credentials,ec.watermark
        FROM email_connections ec WHERE ec.status='connected' AND ec.next_poll_at<=now()
        AND EXISTS(SELECT 1 FROM account_ingestion_channels c WHERE c.owner=ec.owner AND c.email_id=ec.id AND c.enabled)
        ORDER BY ec.next_poll_at,ec.id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&m.id, &m.owner, &m.history, &m.page, &m.recovery, &m.credentials, &m.watermark)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `SAVEPOINT gmail_page`); err != nil {
		return false, err
	}
	cutoff := time.Now().UTC()
	next, err := g.pollPage(ctx, tx, m)
	status, code, delay := "connected", "", 60
	switch {
	case errors.Is(err, errReauthorize):
		status, code = "error", "reconnect_required"
	case err != nil:
		code, delay = "poll_retry", 120
	case next.page != "":
		delay = 1
	}
	if err != nil {
		if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT gmail_page`); rollbackErr != nil {
			return false, rollbackErr
		}
		next = m
	} else if next.page == "" && next.recovery == "" {
		next.watermark = cutoff
	}
	if _, err = tx.ExecContext(ctx, `UPDATE email_connections SET history_id=$3,page_token=$4,recovery_history_id=$5,watermark=$6,
        status=$7,error_code=$8,next_poll_at=now()+make_interval(secs=>$9)
        WHERE owner=$1 AND id=$2`, m.owner, m.id, next.history, next.page, next.recovery, next.watermark, status, code, delay); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

type gmailList struct {
	HistoryID string `json:"historyId"`
	Page      string `json:"nextPageToken"`
	Messages  []struct {
		ID string `json:"id"`
	} `json:"messages"`
	History []struct {
		Added []struct {
			Message struct {
				ID string `json:"id"`
			} `json:"message"`
		} `json:"messagesAdded"`
	} `json:"history"`
}

func (g *Gmail) pollPage(ctx context.Context, tx *sql.Tx, m mailboxState) (mailboxState, error) {
	channels, err := mailboxChannels(ctx, tx, m)
	if err != nil {
		return m, err
	}
	if len(channels) == 0 {
		return m, nil
	}
	n := g.cipher.NonceSize()
	if len(m.credentials) <= n {
		return m, errReauthorize
	}
	refresh, err := g.cipher.Open(nil, m.credentials[:n], m.credentials[n:], []byte(m.owner+":"+m.id))
	if err != nil {
		return m, errReauthorize
	}
	token, err := g.tokens(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {string(refresh)}})
	if err != nil {
		return m, err
	}

	var result gmailList
	q := url.Values{"maxResults": {"5"}}
	if m.page != "" {
		q.Set("pageToken", m.page)
	}
	if m.recovery == "" {
		q.Set("startHistoryId", m.history)
		q.Set("historyTypes", "messageAdded")
		err = g.get(ctx, token.Access, "/history", q, &result)
		if errors.Is(err, errHistoryExpired) {
			var profile gmailProfile
			if err := g.get(ctx, token.Access, "/profile", nil, &profile); err != nil {
				return m, err
			}
			if !numericID.MatchString(profile.History) {
				return m, errors.New("invalid Gmail cursor")
			}
			m.recovery, m.page = profile.History, ""
			return m, nil
		}
	} else {
		var senders []string
		for sender := range channels {
			senders = append(senders, "from:"+sender)
		}
		sort.Strings(senders)
		// A small overlap covers delivery around the last successful cursor.
		q.Set("q", "after:"+strconv.FormatInt(m.watermark.Add(-time.Minute).Unix(), 10)+" {"+strings.Join(senders, " ")+"}")
		err = g.get(ctx, token.Access, "/messages", q, &result)
	}
	if errors.Is(err, errPageInvalid) && m.page != "" {
		m.page = ""
		return m, nil
	}
	if err != nil {
		return m, err
	}
	ids := map[string]bool{}
	for _, msg := range result.Messages {
		ids[msg.ID] = true
	}
	for _, h := range result.History {
		for _, created := range h.Added {
			ids[created.Message.ID] = true
		}
	}
	for id := range ids {
		if !gmailMessageID.MatchString(id) {
			return m, errors.New("invalid Gmail message identifier")
		}
		if err = g.fetchEmail(ctx, tx, m, token.Access, id, channels); err != nil {
			return m, err
		}
	}
	m.page = result.Page
	if m.page == "" {
		if m.recovery != "" {
			m.history, m.recovery = m.recovery, ""
		} else if numericID.MatchString(result.HistoryID) {
			m.history = result.HistoryID
		} else {
			return m, errors.New("invalid Gmail cursor")
		}
	}
	return m, nil
}

func mailboxChannels(ctx context.Context, tx *sql.Tx, m mailboxState) (map[string][]emailChannel, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.id,c.sender,c.provider,c.account_suffix FROM account_ingestion_channels c JOIN financial_accounts a
        ON a.owner=c.owner AND a.id=c.account_id AND a.currency=c.currency
        WHERE c.owner=$1 AND c.email_id=$2 AND c.enabled AND NOT a.is_deleted ORDER BY c.id`, m.owner, m.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[string][]emailChannel{}
	for rows.Next() {
		var c emailChannel
		if err = rows.Scan(&c.id, &c.sender, &c.provider, &c.suffix); err != nil {
			return nil, err
		}
		result[c.sender] = append(result[c.sender], c)
	}
	return result, rows.Err()
}

type gmailHeader struct {
	Name  string
	Value string
}
type gmailPart struct {
	Headers  []gmailHeader
	MimeType string
	Filename string
	Body     struct{ Data string }
	Parts    []gmailPart
}
type gmailMessage struct{ Payload gmailPart }

var googleReceived = regexp.MustCompile(`(?i)\bby mx\.google\.com(?:[[:space:];]|$)`)

var bankSubjects = map[string]string{
	"Techcombank transaction alert": "techcombank",
	"Cake transaction alert":        "cake",
	"VPBank card transaction alert": "vpbank",
}

func financialProvider(headers []gmailHeader) string {
	for _, h := range headers {
		if strings.EqualFold(h.Name, "Subject") {
			return bankSubjects[strings.TrimSpace(h.Value)]
		}
	}
	return ""
}

func verifiedSender(headers []gmailHeader) string {
	var address, verdict string
	googleHop := false
	for _, h := range headers {
		if strings.EqualFold(h.Name, "From") {
			if address != "" {
				return ""
			}
			parsed, err := mail.ParseAddress(h.Value)
			if err != nil {
				return ""
			}
			address = strings.ToLower(parsed.Address)
		}
		if strings.EqualFold(h.Name, "Received") && googleReceived.MatchString(h.Value) {
			googleHop = true
		}
		// Use only the first authentication result at the receiving Gmail hop.
		// A later header may have been supplied by the sender or a forwarder.
		if verdict == "" && strings.EqualFold(h.Name, "Authentication-Results") {
			if !googleHop {
				return ""
			}
			verdict = strings.ToLower(strings.Join(strings.Fields(h.Value), " "))
		}
	}
	if !senderPattern.MatchString(address) || !strings.HasPrefix(verdict, "mx.google.com;") {
		return ""
	}
	domain := strings.SplitN(address, "@", 2)[1]
	for _, result := range strings.Split(verdict, ";")[1:] {
		fields := strings.Fields(result)
		if len(fields) == 0 || fields[0] != "dmarc=pass" {
			continue
		}
		for _, field := range fields[1:] {
			if field == "header.from="+domain {
				return address
			}
		}
	}
	return ""
}

func plainText(part gmailPart, depth int) string {
	if depth > 8 || part.Filename != "" {
		return ""
	}
	if strings.EqualFold(part.MimeType, "text/plain") && part.Body.Data != "" && len(part.Body.Data) < 24<<10 {
		decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(part.Body.Data, "="))
		if err == nil && len(decoded) <= 16<<10 {
			return strings.TrimSpace(string(decoded))
		}
	}
	if part.MimeType == "multipart/alternative" || part.MimeType == "multipart/mixed" {
		for _, child := range part.Parts {
			if text := plainText(child, depth+1); text != "" {
				return text
			}
		}
	}
	return ""
}

func (g *Gmail) fetchEmail(ctx context.Context, tx *sql.Tx, m mailboxState, token, id string, channels map[string][]emailChannel) error {
	var mail gmailMessage
	path := "/messages/" + id
	q := url.Values{"format": {"metadata"}, "metadataHeaders": {"From", "Received", "Authentication-Results", "Subject"}}
	err := g.get(ctx, token, path, q, &mail)
	if errors.Is(err, errHistoryExpired) {
		return nil
	} // Removed from the mailbox after the history event.
	if err != nil {
		return err
	}
	sender := verifiedSender(mail.Payload.Headers)
	provider := financialProvider(mail.Payload.Headers)
	var eligible []emailChannel
	for _, channel := range channels[sender] {
		if channel.provider == provider {
			eligible = append(eligible, channel)
		}
	}
	if len(eligible) == 0 {
		return nil
	}
	body := ""
	err = g.get(ctx, token, path, url.Values{"format": {"full"}}, &mail)
	switch {
	case err == nil:
		body = plainText(mail.Payload, 0)
	case errors.Is(err, errHistoryExpired):
		return nil
	case !errors.Is(err, errResponseTooLarge):
		return err
	}
	// An oversized alert needs review. It must not block this mailbox cursor.

	raw, _ := json.Marshal(map[string]string{"body": body})
	if len(raw) > 17<<10 {
		raw = []byte(`{"body":""}`)
	}
	extracted, parseErr := parse(provider, body)
	matched := false
	for _, candidate := range eligible {
		if candidate.suffix == extracted.suffix {
			matched = true
			break
		}
	}
	for i, channel := range eligible {
		// A recognized alert belongs to the matching masked account. Without
		// a match, keep one copy for review under this mailbox's owner.
		if matched && parseErr == nil {
			if extracted.suffix != channel.suffix {
				continue
			}
		} else if i != 0 {
			continue
		}
		var enabled bool
		err = tx.QueryRowContext(ctx, `SELECT enabled FROM account_ingestion_channels WHERE owner=$1 AND id=$2 FOR UPDATE`, m.owner, channel.id).Scan(&enabled)
		if err != nil {
			return err
		}
		if !enabled {
			continue
		}

		res, err := tx.ExecContext(ctx, `INSERT INTO ingestion_events(owner,channel_id,delivery_key,payload)
            VALUES($1,$2,$3,$4) ON CONFLICT(channel_id,delivery_key) DO NOTHING`, m.owner, channel.id, digest(m.id+":"+id), raw)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			if _, err = tx.ExecContext(ctx, `UPDATE account_ingestion_channels SET verified_at=COALESCE(verified_at,now()),last_event_at=now()
                WHERE owner=$1 AND id=$2`, m.owner, channel.id); err != nil {
				return err
			}
		}
	}
	return nil
}
