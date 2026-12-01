package ingestion

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"fintrack/server/model"
	"fintrack/server/money"
	"fintrack/server/service"
	"fintrack/server/socket"
	"fintrack/server/util"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

type event struct {
	id, owner, channel, account, provider, suffix, currency, body string
	enabled                                                       bool
	attempts                                                      int
	received                                                      time.Time
}

type outcome struct {
	status, reason, transaction string
	posted                      bool
}

func digest(input string) string {
	sum := sha256.Sum256([]byte(input))
	return hex.EncodeToString(sum[:])
}

func Run(ctx context.Context, currency string) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	var retained time.Time
	for {
		for range 25 {
			batch, cancel := context.WithTimeout(ctx, 8*time.Second)
			worked, err := ProcessNext(batch, currency)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("ingestion_worker_failed")
			}
			if !worked || err != nil {
				break
			}
		}
		if time.Since(retained) > time.Hour && ctx.Err() == nil {
			cleanup, cancel := context.WithTimeout(ctx, 10*time.Second)
			if err := retain(cleanup); err != nil {
				slog.Warn("ingestion_retention_failed")
			} else {
				retained = time.Now()
			}
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func retain(ctx context.Context) error {
	tx, err := util.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE ingestion_events SET payload=NULL,
        status=CASE WHEN status='pending' THEN 'review' ELSE status END,
        reason=CASE WHEN status='pending' THEN 'expired' ELSE reason END
        WHERE payload IS NOT NULL AND received_at<now()-interval '14 days'`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM ingestion_events WHERE received_at<now()-interval '90 days'`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE email_connections SET oauth_state_hash=NULL,oauth_expires_at=NULL
        WHERE oauth_expires_at<now()`); err != nil {
		return err
	}
	return tx.Commit()
}

// The row lock is the claim. A crash rolls back the claim, ledger posting,
// enrichment and completion together, so a second worker can retry safely.
func ProcessNext(ctx context.Context, currency string) (bool, error) {
	tx, err := util.BeginLedgerTx(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var e event
	err = tx.QueryRowContext(ctx, `SELECT e.id,e.owner,e.channel_id,c.account_id,c.provider,c.account_suffix,c.currency,
        COALESCE(e.payload->>'body',''),e.attempts,e.received_at
        FROM ingestion_events e JOIN account_ingestion_channels c ON c.owner=e.owner AND c.id=e.channel_id
        WHERE e.status='pending' AND e.available_at<=now()
        ORDER BY e.available_at,e.id LIMIT 1 FOR UPDATE OF e SKIP LOCKED`).Scan(
		&e.id, &e.owner, &e.channel, &e.account, &e.provider, &e.suffix, &e.currency, &e.body, &e.attempts, &e.received)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// This owner lock also serializes channel configuration and fallback
	// categories. Obtain it before locking channels used by the posting.
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,648312))`, e.owner); err != nil {
		return false, err
	}
	err = tx.QueryRowContext(ctx, `SELECT c.enabled AND NOT a.is_deleted AND
        (c.kind='notification' OR EXISTS (SELECT 1 FROM email_connections ec WHERE ec.owner=c.owner AND ec.id=c.email_id AND ec.status='connected'))
        FROM account_ingestion_channels c JOIN financial_accounts a ON a.owner=c.owner AND a.id=c.account_id
        WHERE c.owner=$1 AND c.id=$2 FOR UPDATE OF c`, e.owner, e.channel).Scan(&e.enabled)
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `SAVEPOINT ingestion_post`); err != nil {
		return false, err
	}
	postingCtx := money.WithCurrency(context.WithValue(ctx, util.UserIdKey, e.owner), currency)
	result, processErr := process(postingCtx, tx, e)
	if processErr != nil {
		if _, err = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT ingestion_post`); err != nil {
			return false, err
		}
		result = outcome{status: "pending", reason: "posting_retry"}
		if e.attempts >= 4 {
			result = outcome{status: "review", reason: "posting_failed"}
		}
	}
	delay := 15 * (1 << min(e.attempts, 4))
	if _, err = tx.ExecContext(ctx, `UPDATE ingestion_events SET status=$1,reason=$2,transaction_id=NULLIF($3,''),attempts=attempts+1,
        available_at=now()+make_interval(secs => $4) WHERE owner=$5 AND id=$6`, result.status, result.reason, result.transaction, delay, e.owner, e.id); err != nil {
		return false, err
	}
	lastError := ""
	if result.status == "review" || result.status == "pending" {
		lastError = result.reason
	}
	if _, err = tx.ExecContext(ctx, `UPDATE account_ingestion_channels SET error_code=$3
        WHERE owner=$1 AND id=$2 AND (last_event_at IS NULL OR last_event_at<=$4)`, e.owner, e.channel, lastError, e.received); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	if result.posted {
		for _, collection := range []string{"transactions", "accounts", "savings", "categories"} {
			socket.BroadcastFromContext(postingCtx, map[string]interface{}{"collection": collection, "action": "create"})
		}
	}
	return true, nil
}

func process(ctx context.Context, tx *sql.Tx, e event) (outcome, error) {
	review := func(reason string) (outcome, error) { return outcome{status: "review", reason: reason}, nil }
	if !e.enabled {
		return review("channel_unavailable")
	}
	if e.received.Before(time.Now().Add(-14 * 24 * time.Hour)) {
		return review("expired")
	}
	p, err := parse(e.provider, e.body)
	if err != nil {
		return review("unknown_format")
	}
	if p.currency != e.currency || p.currency != money.Currency(ctx) || p.suffix != e.suffix {
		return review("account_or_currency_mismatch")
	}
	if p.occurredAt.After(e.received.Add(10 * time.Minute)) {
		return review("invalid_event_time")
	}
	v, reason, err := accounting(ctx, tx, e, p)
	if err != nil {
		return outcome{}, err
	}
	if reason != "" {
		return review(reason)
	}
	key := postingKey(e, p, v)
	var existing string
	var amount int64
	var originalEvent string
	err = tx.QueryRowContext(ctx, `SELECT t.id,e.original_amount,e.event_type FROM transactions t
        JOIN transaction_enrichments e ON e.owner=t.creator AND e.transaction_id=t.id
        WHERE t.creator=$1 AND t.request_key=$2`, e.owner, key).Scan(&existing, &amount, &originalEvent)
	if err == nil {
		if amount != int64(p.amount) || (v.Type != "transfer" && originalEvent != p.eventType) {
			return review("conflicting_reference")
		}
		return outcome{status: "completed", reason: "duplicate", transaction: existing}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return outcome{}, err
	}
	f := makeFeatures(p, e.account)
	var party string
	var category, detail score
	if v.Type != "transfer" {
		party, err = resolveCounterparty(ctx, tx, e.owner, p.counterparty)
		if err != nil {
			return outcome{}, err
		}
		category, detail, err = classify(ctx, tx, e.owner, v.Type, party, f)
		if err != nil {
			return outcome{}, err
		}
		v.Category, err = postingCategory(ctx, tx, e.owner, v, category)
		if err != nil {
			return outcome{}, err
		}
		if detail.confidence >= confidenceThreshold {
			v.Detail = &detail.value
		}
	}
	id, err := service.PostIngestionTransaction(ctx, tx, v, key)
	if err != nil {
		return outcome{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO transaction_enrichments(owner,transaction_id,channel_id,event_type,
        counterparty_id,features,predicted_category_id,predicted_detail,category_confidence,detail_confidence,needs_review,original_amount)
        VALUES ($1,$2,$3,$4,NULLIF($5,'')::uuid,$6,NULLIF($7,''),$8,$9,$10,$11,$12)`,
		e.owner, id.Hex(), e.channel, p.eventType, party, encodeFeatures(f), category.value, detail.value, category.confidence, detail.confidence,
		v.Type != "transfer" && (category.confidence < confidenceThreshold || detail.confidence < confidenceThreshold), int64(p.amount))
	if err != nil {
		return outcome{}, err
	}
	return outcome{status: "completed", transaction: id.Hex(), posted: true}, nil
}

func accounting(ctx context.Context, tx *sql.Tx, e event, p parsed) (model.Transaction, string, error) {
	account, err := primitive.ObjectIDFromHex(e.account)
	v := model.Transaction{Currency: p.currency, Amount: p.amount, DateTime: p.occurredAt.UTC()}
	if err != nil {
		return v, "", err
	}
	switch p.purpose {
	case "EXTERNAL", "MOMO":
		if p.peerSuffix != "" {
			return v, "uncertain_transfer", nil
		}
		if p.direction == "+" && p.purpose != "MOMO" {
			v.Type, v.DestinationAccount = "income", account
		} else if p.direction == "-" {
			v.Type, v.SourceAccount = "expense", account
		} else {
			return v, "uncertain_transfer", nil
		}
	case "INTERNAL", "FUNDING", "CARD_REPAYMENT":
		if p.peerSuffix == "" {
			return v, "uncertain_transfer", nil
		}
		if p.purpose == "CARD_REPAYMENT" {
			if p.direction != "-" || (p.peerProvider != "cake" && p.peerProvider != "vpbank") {
				return v, "uncertain_transfer", nil
			}
		} else if p.peerProvider != "techcombank" {
			return v, "uncertain_transfer", nil
		}
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT c.account_id FROM account_ingestion_channels c
            JOIN financial_accounts a ON a.owner=c.owner AND a.id=c.account_id AND a.currency=c.currency
            WHERE c.owner=$1 AND c.currency=$2 AND c.provider=$3 AND c.account_suffix=$4 AND c.enabled AND NOT a.is_deleted LIMIT 2`,
			e.owner, e.currency, p.peerProvider, p.peerSuffix)
		if err != nil {
			return v, "", err
		}
		peers := []string{}
		for rows.Next() {
			var peer string
			if err := rows.Scan(&peer); err != nil {
				rows.Close()
				return v, "", err
			}
			peers = append(peers, peer)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return v, "", err
		}
		if len(peers) != 1 || peers[0] == e.account {
			return v, "uncertain_transfer", nil
		}
		peer, err := primitive.ObjectIDFromHex(peers[0])
		if err != nil {
			return v, "", err
		}
		v.Type, v.SourceAccount, v.DestinationAccount = "transfer", account, peer
		if p.direction == "+" {
			v.SourceAccount, v.DestinationAccount = peer, account
		}
	default:
		return v, "uncertain_transfer", nil
	}
	return v, "", nil
}

func postingKey(e event, p parsed, v model.Transaction) string {
	scope := e.provider + ":" + e.account
	if v.Type == "transfer" {
		scope = v.SourceAccount.Hex() + ":" + v.DestinationAccount.Hex()
	}
	day := p.occurredAt.In(time.FixedZone("ICT", 7*3600)).Format("2006-01-02")
	return "ingestion:" + digest(strings.Join([]string{scope, day, p.reference}, ":"))
}

func resolveCounterparty(ctx context.Context, tx *sql.Tx, owner, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	var id string
	err := tx.QueryRowContext(ctx, `SELECT counterparty_id FROM counterparty_aliases WHERE owner=$1 AND alias=$2`, owner, name).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO counterparties(owner,name) VALUES($1,$2)
        ON CONFLICT(owner,name) DO UPDATE SET name=excluded.name RETURNING id`, owner, name).Scan(&id)
	return id, err
}

func postingCategory(ctx context.Context, tx *sql.Tx, owner string, v model.Transaction, category score) (primitive.ObjectID, error) {
	if category.value != "" && category.confidence >= confidenceThreshold {
		return primitive.ObjectIDFromHex(category.value)
	}
	id := primitive.NewObjectID()
	var chosen string
	err := tx.QueryRowContext(ctx, `SELECT id FROM categories WHERE owner=$1 AND currency=$2 AND type=$3
        AND name='Uncategorized' AND NOT is_deleted ORDER BY id LIMIT 1`, owner, v.Currency, v.Type).Scan(&chosen)
	if err == nil {
		return primitive.ObjectIDFromHex(chosen)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO categories(id,owner,currency,type,name) VALUES($1,$2,$3,$4,'Uncategorized')`,
		id.Hex(), owner, v.Currency, v.Type); err != nil {
		return id, fmt.Errorf("fallback category: %w", err)
	}
	return id, nil
}
