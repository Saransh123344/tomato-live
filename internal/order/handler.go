package order

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Saransh123344/tomato-live/internal/auth"
)

type StatusHook func(orderID, status string)

type Handler struct {
	pool         *pgxpool.Pool
	onStatusHook StatusHook
}

func NewHandler(pool *pgxpool.Pool, onStatus StatusHook) *Handler {
	return &Handler{pool: pool, onStatusHook: onStatus}
}

type OrderItem struct {
	MenuItemID string `json:"menu_item_id"`
	Name       string `json:"name"`
	PricePaise int64  `json:"price_paise"`
	Quantity   int    `json:"quantity"`
}

type OrderDTO struct {
	ID           string      `json:"id"`
	CustomerID   string      `json:"customer_id"`
	RestaurantID string      `json:"restaurant_id"`
	RiderID      *string     `json:"rider_id,omitempty"`
	Status       string      `json:"status"`
	Total        int64       `json:"total"`
	Items        []OrderItem `json:"items"`
	PaidAt       *time.Time  `json:"paid_at,omitempty"`
	DropLat      float64     `json:"drop_lat"`
	DropLng      float64     `json:"drop_lng"`
	CreatedAt    time.Time   `json:"created_at"`
	UpdatedAt    time.Time   `json:"updated_at"`
}

type createOrderItemReq struct {
	MenuItemID string `json:"menu_item_id"`
	ID         string `json:"id"`
	Quantity   int    `json:"quantity"`
	Qty        int    `json:"qty"`
}

type createOrderReq struct {
	RestaurantID string               `json:"restaurant_id"`
	Items        []createOrderItemReq `json:"items"`
	DropLat      *float64             `json:"drop_lat"`
	DropLng      *float64             `json:"drop_lng"`
	Drop         *struct {
		Lat float64 `json:"lat"`
		Lng float64 `json:"lng"`
	} `json:"drop"`
}

func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.ClaimsFromContext(r.Context())
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idemKey == "" {
		auth.WriteError(w, http.StatusBadRequest, "MISSING_IDEMPOTENCY_KEY", "Idempotency-Key header is required", nil)
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		auth.WriteError(w, http.StatusBadRequest, "INVALID_BODY", "failed to read body", nil)
		return
	}
	sum := sha256.Sum256(rawBody)
	bodyHash := hex.EncodeToString(sum[:])

	var req createOrderReq
	if err := json.Unmarshal(rawBody, &req); err != nil {
		auth.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "invalid request body", nil)
		return
	}
	if strings.TrimSpace(req.RestaurantID) == "" {
		auth.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "restaurant_id is required", nil)
		return
	}

	// Fast path: check if idempotency key already exists.
	if existing, statusCode, handled := h.lookupIdempotency(r.Context(), claims.UserID, idemKey, bodyHash); handled {
		if statusCode == http.StatusConflict {
			auth.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "Idempotency-Key already used with a different payload", nil)
			return
		}
		auth.WriteJSON(w, statusCode, existing)
		return
	}

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	// Verify restaurant exists.
	var restExists bool
	if err := tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM restaurants WHERE id = $1)`, req.RestaurantID).Scan(&restExists); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}
	if !restExists {
		auth.WriteError(w, http.StatusNotFound, "RESTAURANT_NOT_FOUND", "restaurant not found", nil)
		return
	}

	// Resolve drop coordinates (explicit or customer default).
	var dropLat, dropLng float64
	switch {
	case req.DropLat != nil && req.DropLng != nil:
		dropLat, dropLng = *req.DropLat, *req.DropLng
	case req.Drop != nil:
		dropLat, dropLng = req.Drop.Lat, req.Drop.Lng
	default:
		if err := tx.QueryRow(r.Context(), `SELECT default_lat, default_lng FROM users WHERE id = $1`, claims.UserID).Scan(&dropLat, &dropLng); err != nil {
			dropLat, dropLng = 28.6139, 77.2090
		}
	}

	// Resolve items and calculate total server-side in paise.
	resolvedItems, totalPaise, err := h.resolveItems(r.Context(), tx, req.RestaurantID, req.Items)
	if err != nil {
		auth.WriteError(w, http.StatusBadRequest, "INVALID_ITEMS", err.Error(), nil)
		return
	}
	itemsJSON, _ := json.Marshal(resolvedItems)

	orderID := "ord_" + uuid.NewString()
	var dto OrderDTO
	err = tx.QueryRow(r.Context(),
		`INSERT INTO orders (id, customer_id, restaurant_id, status, total_paise, items, drop_lat, drop_lng)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 RETURNING id, customer_id, restaurant_id, rider_id, status, total_paise, paid_at, drop_lat, drop_lng, created_at, updated_at`,
		orderID, claims.UserID, req.RestaurantID, StatusPlaced, totalPaise, itemsJSON, dropLat, dropLng,
	).Scan(&dto.ID, &dto.CustomerID, &dto.RestaurantID, &dto.RiderID, &dto.Status, &dto.Total, &dto.PaidAt, &dto.DropLat, &dto.DropLng, &dto.CreatedAt, &dto.UpdatedAt)
	if err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to create order", nil)
		return
	}
	dto.Items = resolvedItems

	if _, err := tx.Exec(r.Context(),
		`INSERT INTO order_events (order_id, from_status, to_status, actor_id, actor_role)
		 VALUES ($1, NULL, $2, $3, $4)`,
		orderID, StatusPlaced, claims.UserID, claims.Role,
	); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to record order event", nil)
		return
	}

	if _, err := tx.Exec(r.Context(),
		`INSERT INTO idempotency_keys (customer_id, key, body_hash, order_id)
		 VALUES ($1, $2, $3, $4)`,
		claims.UserID, idemKey, bodyHash, orderID,
	); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			// Concurrent duplicate request won the race; rollback and return winner.
			_ = tx.Rollback(r.Context())
			if existing, statusCode, handled := h.lookupIdempotency(r.Context(), claims.UserID, idemKey, bodyHash); handled {
				if statusCode == http.StatusConflict {
					auth.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "Idempotency-Key already used with a different payload", nil)
					return
				}
				auth.WriteJSON(w, statusCode, existing)
				return
			}
		}
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to save idempotency key", nil)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "commit failed", nil)
		return
	}

	auth.WriteJSON(w, http.StatusCreated, dto)
}

func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.ClaimsFromContext(r.Context())
	orderID := chi.URLParam(r, "id")

	dto, err := h.fetchOrder(r.Context(), orderID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			auth.WriteError(w, http.StatusNotFound, "ORDER_NOT_FOUND", "order not found", nil)
			return
		}
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}

	allowed := claims.Role == auth.RoleAdmin ||
		dto.CustomerID == claims.UserID ||
		dto.RestaurantID == claims.UserID ||
		(dto.RiderID != nil && *dto.RiderID == claims.UserID)
	if !allowed {
		auth.WriteError(w, http.StatusForbidden, "FORBIDDEN", "not allowed to view this order", nil)
		return
	}

	auth.WriteJSON(w, http.StatusOK, dto)
}

type updateStatusReq struct {
	Status string `json:"status"`
}

func (h *Handler) UpdateStatus(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.ClaimsFromContext(r.Context())
	orderID := chi.URLParam(r, "id")

	var req updateStatusReq
	if err := auth.DecodeJSON(r, &req); err != nil {
		auth.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "invalid request body", nil)
		return
	}
	target := strings.ToUpper(strings.TrimSpace(req.Status))
	if target == "" {
		auth.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "status is required", nil)
		return
	}

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	// Lock order first (strict lock order: order -> offer -> rider).
	var dto OrderDTO
	var itemsRaw []byte
	err = tx.QueryRow(r.Context(),
		`SELECT id, customer_id, restaurant_id, rider_id, status, total_paise, items, paid_at, drop_lat, drop_lng, created_at, updated_at
		 FROM orders WHERE id = $1 FOR UPDATE`,
		orderID,
	).Scan(&dto.ID, &dto.CustomerID, &dto.RestaurantID, &dto.RiderID, &dto.Status, &dto.Total, &itemsRaw, &dto.PaidAt, &dto.DropLat, &dto.DropLng, &dto.CreatedAt, &dto.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			auth.WriteError(w, http.StatusNotFound, "ORDER_NOT_FOUND", "order not found", nil)
			return
		}
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}
	_ = json.Unmarshal(itemsRaw, &dto.Items)

	isOwnerCust := dto.CustomerID == claims.UserID
	isOwnerRest := dto.RestaurantID == claims.UserID
	isAssignedRider := dto.RiderID != nil && *dto.RiderID == claims.UserID

	if tErr := ValidateTransition(dto.Status, target, claims.Role, dto.PaidAt != nil, isOwnerCust, isOwnerRest, isAssignedRider); tErr != nil {
		httpCode := http.StatusConflict
		if tErr.Code == "FORBIDDEN" {
			httpCode = http.StatusForbidden
		}
		auth.WriteError(w, httpCode, tErr.Code, tErr.Message, map[string]any{
			"from": tErr.From,
			"to":   tErr.To,
		})
		return
	}

	prevStatus := dto.Status
	if err := tx.QueryRow(r.Context(),
		`UPDATE orders SET status = $1, updated_at = now() WHERE id = $2 RETURNING updated_at`,
		target, orderID,
	).Scan(&dto.UpdatedAt); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to update status", nil)
		return
	}
	dto.Status = target

	if _, err := tx.Exec(r.Context(),
		`INSERT INTO order_events (order_id, from_status, to_status, actor_id, actor_role)
		 VALUES ($1, $2, $3, $4, $5)`,
		orderID, prevStatus, target, claims.UserID, claims.Role,
	); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to insert order event", nil)
		return
	}

	switch target {
	case StatusReady:
		// Enqueue async dispatch job atomically with the READY transition.
		if _, err := tx.Exec(r.Context(),
			`INSERT INTO jobs (kind, order_id, payload, run_at) VALUES ('dispatch', $1, '{}'::jsonb, now())`,
			orderID,
		); err != nil {
			auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to enqueue dispatch job", nil)
			return
		}

	case StatusDelivered:
		if dto.RiderID != nil {
			if _, err := tx.Exec(r.Context(),
				`UPDATE riders SET load = GREATEST(load - 1, 0) WHERE user_id = $1`,
				*dto.RiderID,
			); err != nil {
				auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to release rider capacity", nil)
				return
			}
		}

	case StatusCancelled:
		// Release any pending offer or assigned rider (lock order: order -> offer -> rider).
		var pendingRiderID string
		err := tx.QueryRow(r.Context(),
			`UPDATE offers SET status = 'CANCELLED', updated_at = now()
			 WHERE order_id = $1 AND status = 'PENDING'
			 RETURNING rider_id`,
			orderID,
		).Scan(&pendingRiderID)
		if err == nil && pendingRiderID != "" {
			_, _ = tx.Exec(r.Context(), `UPDATE riders SET load = GREATEST(load - 1, 0) WHERE user_id = $1`, pendingRiderID)
		} else if dto.RiderID != nil {
			_, _ = tx.Exec(r.Context(), `UPDATE riders SET load = GREATEST(load - 1, 0) WHERE user_id = $1`, *dto.RiderID)
		}
	}

	if err := tx.Commit(r.Context()); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "commit failed", nil)
		return
	}

	if h.onStatusHook != nil {
		h.onStatusHook(dto.ID, dto.Status)
	}

	auth.WriteJSON(w, http.StatusOK, dto)
}

func (h *Handler) lookupIdempotency(ctx context.Context, customerID, key, bodyHash string) (*OrderDTO, int, bool) {
	var storedHash, orderID string
	err := h.pool.QueryRow(ctx,
		`SELECT body_hash, order_id FROM idempotency_keys WHERE customer_id = $1 AND key = $2`,
		customerID, key,
	).Scan(&storedHash, &orderID)
	if err != nil {
		return nil, 0, false
	}
	if storedHash != bodyHash {
		return nil, http.StatusConflict, true
	}
	dto, err := h.fetchOrder(ctx, orderID)
	if err != nil {
		return nil, 0, false
	}
	return dto, http.StatusOK, true
}

func (h *Handler) fetchOrder(ctx context.Context, orderID string) (*OrderDTO, error) {
	var dto OrderDTO
	var itemsRaw []byte
	err := h.pool.QueryRow(ctx,
		`SELECT id, customer_id, restaurant_id, rider_id, status, total_paise, items, paid_at, drop_lat, drop_lng, created_at, updated_at
		 FROM orders WHERE id = $1`,
		orderID,
	).Scan(&dto.ID, &dto.CustomerID, &dto.RestaurantID, &dto.RiderID, &dto.Status, &dto.Total, &itemsRaw, &dto.PaidAt, &dto.DropLat, &dto.DropLng, &dto.CreatedAt, &dto.UpdatedAt)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(itemsRaw, &dto.Items)
	return &dto, nil
}

func (h *Handler) resolveItems(ctx context.Context, tx pgx.Tx, restaurantID string, reqItems []createOrderItemReq) ([]OrderItem, int64, error) {
	if len(reqItems) == 0 {
		var it OrderItem
		err := tx.QueryRow(ctx,
			`SELECT id, name, price_paise FROM menu_items WHERE restaurant_id = $1 ORDER BY is_default DESC, id ASC LIMIT 1`,
			restaurantID,
		).Scan(&it.MenuItemID, &it.Name, &it.PricePaise)
		if err != nil {
			return nil, 0, errors.New("restaurant has no menu items")
		}
		it.Quantity = 1
		return []OrderItem{it}, it.PricePaise, nil
	}

	resolved := make([]OrderItem, 0, len(reqItems))
	var total int64
	for _, ri := range reqItems {
		itemID := strings.TrimSpace(ri.MenuItemID)
		if itemID == "" {
			itemID = strings.TrimSpace(ri.ID)
		}
		qty := ri.Quantity
		if qty <= 0 {
			qty = ri.Qty
		}
		if qty <= 0 {
			qty = 1
		}

		var it OrderItem
		var err error
		if itemID != "" {
			err = tx.QueryRow(ctx,
				`SELECT id, name, price_paise FROM menu_items WHERE id = $1 AND restaurant_id = $2`,
				itemID, restaurantID,
			).Scan(&it.MenuItemID, &it.Name, &it.PricePaise)
		} else {
			err = tx.QueryRow(ctx,
				`SELECT id, name, price_paise FROM menu_items WHERE restaurant_id = $1 ORDER BY is_default DESC, id ASC LIMIT 1`,
				restaurantID,
			).Scan(&it.MenuItemID, &it.Name, &it.PricePaise)
		}
		if err != nil {
			return nil, 0, errors.New("invalid menu item for restaurant")
		}
		it.Quantity = qty
		resolved = append(resolved, it)
		total += it.PricePaise * int64(qty)
	}
	return resolved, total, nil
}
