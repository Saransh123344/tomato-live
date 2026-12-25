package payment

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Saransh123344/tomato-live/internal/auth"
)

const MaxSignatureAge = 5 * time.Minute

type Handler struct {
	pool   *pgxpool.Pool
	secret string
	nowFn  func() time.Time
}

func NewHandler(pool *pgxpool.Pool, secret string) *Handler {
	return &Handler{
		pool:   pool,
		secret: secret,
		nowFn:  func() time.Time { return time.Now().UTC() },
	}
}

type webhookEvent struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Data struct {
		OrderID string `json:"order_id"`
		Amount  int64  `json:"amount"`
	} `json:"data"`
}

func VerifySignature(header, secret string, rawBody []byte, now time.Time) (string, error) {
	if strings.TrimSpace(header) == "" {
		return "INVALID_SIGNATURE", errors.New("missing X-Signature header")
	}
	var tsStr, sigHex string
	for _, part := range strings.Split(header, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "t":
			tsStr = kv[1]
		case "v1":
			sigHex = kv[1]
		}
	}
	if tsStr == "" || sigHex == "" {
		return "INVALID_SIGNATURE", errors.New("malformed X-Signature header")
	}

	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return "INVALID_SIGNATURE", errors.New("invalid signature timestamp")
	}
	age := now.Sub(time.Unix(ts, 0))
	if age < -MaxSignatureAge || age > MaxSignatureAge {
		return "STALE_SIGNATURE", errors.New("webhook signature timestamp outside tolerance window")
	}

	gotSig, err := hex.DecodeString(sigHex)
	if err != nil {
		return "INVALID_SIGNATURE", errors.New("invalid signature hex")
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(fmt.Sprintf("%d.", ts)))
	mac.Write(rawBody)
	expected := mac.Sum(nil)

	if !hmac.Equal(gotSig, expected) {
		return "INVALID_SIGNATURE", errors.New("signature verification failed")
	}
	return "", nil
}

func (h *Handler) Webhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		auth.WriteError(w, http.StatusBadRequest, "INVALID_BODY", "failed to read webhook body", nil)
		return
	}

	if code, err := VerifySignature(r.Header.Get("X-Signature"), h.secret, rawBody, h.nowFn()); err != nil {
		auth.WriteError(w, http.StatusUnauthorized, code, err.Error(), nil)
		return
	}

	var ev webhookEvent
	if err := json.Unmarshal(rawBody, &ev); err != nil {
		auth.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "invalid webhook JSON", nil)
		return
	}
	if strings.TrimSpace(ev.ID) == "" || strings.TrimSpace(ev.Data.OrderID) == "" {
		auth.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "id and data.order_id are required", nil)
		return
	}
	if ev.Type != "payment.succeeded" {
		auth.WriteJSON(w, http.StatusOK, map[string]any{"status": "ignored", "type": ev.Type})
		return
	}

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	// Idempotent deduplication by event_id.
	var already bool
	if err := tx.QueryRow(r.Context(),
		`SELECT EXISTS(SELECT 1 FROM payment_events WHERE event_id = $1)`, ev.ID,
	).Scan(&already); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}
	if already {
		auth.WriteJSON(w, http.StatusOK, map[string]any{
			"status":   "already_processed",
			"event_id": ev.ID,
			"order_id": ev.Data.OrderID,
		})
		return
	}

	var totalPaise int64
	err = tx.QueryRow(r.Context(),
		`SELECT total_paise FROM orders WHERE id = $1 FOR UPDATE`,
		ev.Data.OrderID,
	).Scan(&totalPaise)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			auth.WriteError(w, http.StatusNotFound, "ORDER_NOT_FOUND", "order not found", nil)
			return
		}
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}

	if ev.Data.Amount != totalPaise {
		auth.WriteError(w, http.StatusBadRequest, "AMOUNT_MISMATCH", "payment amount does not match order total", map[string]any{
			"expected": totalPaise,
			"received": ev.Data.Amount,
		})
		return
	}

	if _, err := tx.Exec(r.Context(),
		`INSERT INTO payment_events (event_id, order_id, amount_paise) VALUES ($1, $2, $3)`,
		ev.ID, ev.Data.OrderID, ev.Data.Amount,
	); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to record payment event", nil)
		return
	}

	if _, err := tx.Exec(r.Context(),
		`UPDATE orders SET paid_at = COALESCE(paid_at, now()), updated_at = now() WHERE id = $1`,
		ev.Data.OrderID,
	); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to mark order paid", nil)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "commit failed", nil)
		return
	}

	auth.WriteJSON(w, http.StatusOK, map[string]any{
		"status":   "processed",
		"event_id": ev.ID,
		"order_id": ev.Data.OrderID,
	})
}
