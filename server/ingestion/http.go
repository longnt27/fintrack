package ingestion

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"fintrack/server/money"
	"fintrack/server/util"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

var suffixPattern = regexp.MustCompile(`^[0-9]{4}$`)
var senderPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._+-]{0,63}@[a-z0-9-]+(?:\.[a-z0-9-]+)+$`)

type channelInput struct {
	Kind       string `json:"kind"`
	Provider   string `json:"provider"`
	Suffix     string `json:"suffix"`
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"deviceName"`
	EmailID    string `json:"emailId"`
	Sender     string `json:"sender"`
}

func randomSecret() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func Register(r *gin.Engine, api *gin.RouterGroup, gmail *Gmail) {
	if gmail != nil {
		r.GET("/api/ingestion/gmail/callback", gmail.callback)
	}
	routes := api.Group("/ingestion", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
		c.Next()
	})
	routes.GET("/accounts/:id", func(c *gin.Context) { settings(c, gmail != nil) })
	routes.POST("/accounts/:id/channels", createChannel)
	routes.PUT("/channels/:id", updateChannel)
	routes.DELETE("/devices/:id", revokeDevice)
	routes.GET("/review", listReview)
	routes.PUT("/review/:id", updateReview)
	routes.PUT("/rules/:id", setRule)
	if gmail != nil {
		routes.POST("/gmail/connect", gmail.authorize)
	}
	routes.PUT("/gmail/:id/poll", scheduleEmail)
	routes.DELETE("/gmail/:id", disableEmail)
}

func ownerAccount(ctx context.Context, id string) error {
	if _, err := primitive.ObjectIDFromHex(id); err != nil {
		return sql.ErrNoRows
	}
	var one int
	return util.DB.QueryRowContext(ctx, `SELECT 1 FROM financial_accounts
       WHERE id=$1 AND owner=$2 AND currency=$3 AND NOT is_deleted`, id, util.UserID(ctx), money.Currency(ctx)).Scan(&one)
}

func settings(c *gin.Context, gmail bool) {
	ctx := c.Request.Context()
	if err := ownerAccount(ctx, c.Param("id")); err != nil {
		writeError(c, err)
		return
	}
	var raw []byte
	err := util.DB.QueryRowContext(ctx, `SELECT jsonb_build_object(
        'channels',COALESCE((SELECT jsonb_agg(jsonb_build_object(
            'id',c.id,'kind',c.kind,'provider',c.provider,'suffix',c.account_suffix,'deviceId',c.device_id,
            'emailId',c.email_id,'sender',c.sender,'enabled',c.enabled,'verifiedAt',c.verified_at,'lastEventAt',c.last_event_at,
            'status',CASE WHEN NOT c.enabled THEN 'disabled' WHEN d.revoked_at IS NOT NULL THEN 'revoked'
                WHEN ec.status IS NOT NULL AND ec.status<>'connected' THEN ec.status WHEN c.verified_at IS NULL THEN 'unverified' ELSE 'connected' END,
            'error',COALESCE(NULLIF(ec.error_code,''),c.error_code,'')) ORDER BY c.kind,c.provider)
            FROM account_ingestion_channels c
            LEFT JOIN ingestion_devices d ON d.owner=c.owner AND d.id=c.device_id
            LEFT JOIN email_connections ec ON ec.owner=c.owner AND ec.id=c.email_id
            WHERE c.owner=$1 AND c.account_id=$2),'[]'::jsonb),
        'devices',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',id,'name',name)) FROM ingestion_devices
            WHERE owner=$1 AND revoked_at IS NULL),'[]'::jsonb),
        'mailboxes',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',id,'name',mailbox,'status',status,'error',error_code))
            FROM email_connections WHERE owner=$1),'[]'::jsonb),
        'gmailAvailable',$3::boolean) `, util.UserID(ctx), c.Param("id"), gmail).Scan(&raw)
	writeJSON(c, raw, err)
}

func createChannel(c *gin.Context) {
	ctx := c.Request.Context()
	account, owner, currency := c.Param("id"), util.UserID(ctx), money.Currency(ctx)
	if err := ownerAccount(ctx, account); err != nil {
		writeError(c, err)
		return
	}
	var input channelInput
	if c.ShouldBindJSON(&input) != nil || !validProvider(input.Provider) || !suffixPattern.MatchString(input.Suffix) ||
		(input.Kind != "notification" && input.Kind != "email") {
		c.JSON(400, gin.H{"error": "Invalid tracking channel"})
		return
	}
	if currency != "VND" {
		c.JSON(400, gin.H{"error": "These ingestion sources require a VND ledger"})
		return
	}
	tx, err := util.DB.BeginTx(ctx, nil)
	if err != nil {
		writeError(c, err)
		return
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,648312))`, owner); err != nil {
		writeError(c, err)
		return
	}
	var conflicting bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_ingestion_channels WHERE owner=$1 AND provider=$2
        AND ((account_suffix=$3 AND account_id<>$4) OR (account_id=$4 AND account_suffix<>$3)))`,
		owner, input.Provider, input.Suffix, account).Scan(&conflicting)
	if err != nil {
		writeError(c, err)
		return
	}
	if conflicting {
		c.JSON(409, gin.H{"error": "Both channels for the same bank account must use the same FinTrack account and masked digits"})
		return
	}
	var device, email, sender any
	var token string
	if input.Kind == "notification" {
		if input.DeviceID == "" {
			name := strings.TrimSpace(input.DeviceName)
			if len(name) == 0 || len(name) > 80 {
				c.JSON(400, gin.H{"error": "Enter a device name"})
				return
			}
			token = randomSecret()
			var id string
			if err = tx.QueryRowContext(ctx, `INSERT INTO ingestion_devices(owner,name,token_hash)
                VALUES($1,$2,$3) RETURNING id`, owner, name, digest(token)).Scan(&id); err != nil {
				writeError(c, err)
				return
			}
			device = id
		} else {
			var one int
			if !validID(input.DeviceID) {
				c.Status(400)
				return
			}
			err = tx.QueryRowContext(ctx, `SELECT 1 FROM ingestion_devices WHERE owner=$1 AND id=$2 AND revoked_at IS NULL FOR SHARE`, owner, input.DeviceID).Scan(&one)
			if err != nil {
				writeError(c, err)
				return
			}
			device = input.DeviceID
		}
	} else {
		var one int
		emailSender := strings.ToLower(strings.TrimSpace(input.Sender))
		if !validID(input.EmailID) || len(emailSender) > 254 || !senderPattern.MatchString(emailSender) {
			c.JSON(400, gin.H{"error": "Select an authorized mailbox and enter the exact bank sender"})
			return
		}
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM email_connections WHERE owner=$1 AND id=$2 AND status='connected' FOR SHARE`, owner, input.EmailID).Scan(&one)
		if err != nil {
			writeError(c, err)
			return
		}
		email, sender = input.EmailID, emailSender
	}
	var id string
	err = tx.QueryRowContext(ctx, `INSERT INTO account_ingestion_channels(owner,account_id,currency,kind,provider,account_suffix,device_id,email_id,sender)
        VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING RETURNING id`,
		owner, account, currency, input.Kind, input.Provider, input.Suffix, device, email, sender).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(409, gin.H{"error": "A channel with this account or suffix is already configured"})
		return
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(201, gin.H{"id": id, "token": token})
}

func updateChannel(c *gin.Context) {
	ctx := c.Request.Context()
	id := c.Param("id")
	var input struct {
		Enabled   *bool  `json:"enabled"`
		NewDevice string `json:"newDevice"`
	}
	if !validID(id) || c.ShouldBindJSON(&input) != nil ||
		((input.Enabled == nil) == (input.NewDevice == "")) || len(input.NewDevice) > 80 {
		c.Status(400)
		return
	}
	if input.Enabled != nil {
		res, err := util.DB.ExecContext(ctx, `UPDATE account_ingestion_channels SET enabled=$3 WHERE owner=$1 AND id=$2`, util.UserID(ctx), id, *input.Enabled)
		writeUpdated(c, res, err)
		return
	}
	name := strings.TrimSpace(input.NewDevice)
	if name == "" {
		c.Status(400)
		return
	}
	tx, err := util.DB.BeginTx(ctx, nil)
	if err != nil {
		writeError(c, err)
		return
	}
	defer tx.Rollback()
	var oldDevice string
	err = tx.QueryRowContext(ctx, `SELECT device_id FROM account_ingestion_channels
        WHERE owner=$1 AND id=$2 AND kind='notification' FOR UPDATE`, util.UserID(ctx), id).Scan(&oldDevice)
	if err != nil {
		writeError(c, err)
		return
	}
	token := randomSecret()
	var newID string
	err = tx.QueryRowContext(ctx, `INSERT INTO ingestion_devices(owner,name,token_hash) VALUES($1,$2,$3) RETURNING id`, util.UserID(ctx), name, digest(token)).Scan(&newID)
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE account_ingestion_channels SET device_id=$3,verified_at=NULL WHERE owner=$1 AND id=$2`, util.UserID(ctx), id, newID)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE ingestion_devices d SET revoked_at=now() WHERE d.owner=$1 AND d.id=$2
            AND NOT EXISTS (SELECT 1 FROM account_ingestion_channels c WHERE c.owner=d.owner AND c.device_id=d.id)`, util.UserID(ctx), oldDevice)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		writeError(c, err)
		return
	}
	c.JSON(200, gin.H{"id": id, "token": token})
}

func revokeDevice(c *gin.Context) {
	if !validID(c.Param("id")) {
		c.Status(400)
		return
	}
	ctx := c.Request.Context()
	result, err := util.DB.ExecContext(ctx, `UPDATE ingestion_devices SET revoked_at=COALESCE(revoked_at,now()) WHERE owner=$1 AND id=$2`, util.UserID(ctx), c.Param("id"))
	writeUpdated(c, result, err)
}

func listReview(c *gin.Context) {
	ctx := c.Request.Context()
	var raw []byte
	err := util.DB.QueryRowContext(ctx, `SELECT COALESCE(jsonb_agg(to_jsonb(i) ORDER BY i."receivedAt" DESC),'[]'::jsonb)
        FROM (SELECT e.id,e.reason,e.received_at AS "receivedAt",e.payload->>'body' AS body,c.provider
        FROM ingestion_events e JOIN account_ingestion_channels c ON c.owner=e.owner AND c.id=e.channel_id
        WHERE e.owner=$1 AND e.status='review' ORDER BY e.received_at DESC,e.id LIMIT 25) i`, util.UserID(ctx)).Scan(&raw)
	writeJSON(c, raw, err)
}

func updateReview(c *gin.Context) {
	var value struct {
		Action string `json:"action"`
	}
	if !validID(c.Param("id")) || c.ShouldBindJSON(&value) != nil || (value.Action != "retry" && value.Action != "discard") {
		c.Status(400)
		return
	}
	ctx := c.Request.Context()
	res, err := util.DB.ExecContext(ctx, `UPDATE ingestion_events SET
        status=CASE WHEN $3='retry' THEN 'pending' ELSE 'discarded' END,
        payload=CASE WHEN $3='retry' THEN payload ELSE NULL END,
        attempts=0,reason='',available_at=now() WHERE owner=$1 AND id=$2 AND status='review'
        AND ($3='discard' OR (payload IS NOT NULL AND received_at>=now()-interval '14 days'))`, util.UserID(ctx), c.Param("id"), value.Action)
	writeUpdated(c, res, err)
}

func setRule(c *gin.Context) {
	id := c.Param("id")
	var input struct {
		Category string `json:"category"`
		Detail   string `json:"detail"`
	}
	if _, err := primitive.ObjectIDFromHex(id); err != nil || c.ShouldBindJSON(&input) != nil || len(input.Detail) > 120 {
		c.Status(400)
		return
	}
	ctx := c.Request.Context()
	res, err := util.DB.ExecContext(ctx, `INSERT INTO classification_rules(owner,counterparty_id,kind,category_id,detail)
        SELECT e.owner,e.counterparty_id,t.type,c.id,NULLIF($4,'') FROM transaction_enrichments e
        JOIN transactions t ON t.creator=e.owner AND t.id=e.transaction_id AND NOT t.is_deleted AND t.type IN ('expense','income')
        LEFT JOIN categories c ON c.owner=e.owner AND c.id=$3 AND c.type=t.type AND c.currency=t.currency AND NOT c.is_deleted AND c.name<>'Uncategorized'
        WHERE e.owner=$1 AND e.transaction_id=$2 AND e.counterparty_id IS NOT NULL
            AND ($3='' OR c.id IS NOT NULL) AND (c.id IS NOT NULL OR $4<>'')
        ON CONFLICT(owner,counterparty_id,kind) DO UPDATE SET category_id=excluded.category_id,detail=excluded.detail`, util.UserID(ctx), id, input.Category, strings.TrimSpace(input.Detail))
	writeUpdated(c, res, err)
}

func validID(raw string) bool {
	value, err := uuid.Parse(raw)
	return err == nil && value.String() == raw
}

func writeError(c *gin.Context, err error) {
	status := http.StatusServiceUnavailable
	if errors.Is(err, sql.ErrNoRows) {
		status = http.StatusNotFound
	}
	c.JSON(status, gin.H{"error": http.StatusText(status)})
}

func writeUpdated(c *gin.Context, result sql.Result, err error) {
	if err == nil {
		var rows int64
		rows, err = result.RowsAffected()
		if err == nil && rows == 0 {
			err = sql.ErrNoRows
		}
	}
	if err != nil {
		writeError(c, err)
		return
	}
	c.Status(204)
}

func writeJSON(c *gin.Context, raw []byte, err error) {
	if err != nil {
		writeError(c, err)
		return
	}
	c.Data(200, "application/json", raw)
}

func scheduleEmail(c *gin.Context) {
	if !validID(c.Param("id")) {
		c.Status(400)
		return
	}
	ctx := c.Request.Context()
	res, err := util.DB.ExecContext(ctx, `UPDATE email_connections SET next_poll_at=LEAST(next_poll_at,$3)
        WHERE owner=$1 AND id=$2 AND status='connected'`, util.UserID(ctx), c.Param("id"), time.Now())
	writeUpdated(c, res, err)
}

func disableEmail(c *gin.Context) {
	if !validID(c.Param("id")) {
		c.Status(400)
		return
	}
	ctx := c.Request.Context()
	res, err := util.DB.ExecContext(ctx, `UPDATE email_connections SET status='disabled',credentials=NULL,
        oauth_state_hash=NULL,oauth_expires_at=NULL,error_code='' WHERE owner=$1 AND id=$2`, util.UserID(ctx), c.Param("id"))
	writeUpdated(c, res, err)
}
