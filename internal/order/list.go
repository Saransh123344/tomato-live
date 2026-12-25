package order

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Saransh123344/tomato-live/internal/auth"
)


type MenuItemDTO struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	PricePaise int64  `json:"price_paise"`
	IsDefault  bool   `json:"is_default"`
}

type RestaurantDTO struct {
	ID          string        `json:"id"`
	Name        string        `json:"name"`
	Lat         float64       `json:"lat"`
	Lng         float64       `json:"lng"`
	PrepTimeSec int           `json:"prep_time_sec"`
	Menu        []MenuItemDTO `json:"menu"`
}

// List returns recent orders scoped to the authenticated actor's role.
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.ClaimsFromContext(r.Context())

	var (
		query string
		args  []any
	)
	switch claims.Role {
	case auth.RoleCustomer:
		query = `SELECT id, customer_id, restaurant_id, rider_id, status, total_paise, items, paid_at, drop_lat, drop_lng, created_at, updated_at
		         FROM orders WHERE customer_id = $1 ORDER BY created_at DESC LIMIT 50`
		args = []any{claims.UserID}
	case auth.RoleRestaurant:
		query = `SELECT id, customer_id, restaurant_id, rider_id, status, total_paise, items, paid_at, drop_lat, drop_lng, created_at, updated_at
		         FROM orders WHERE restaurant_id = $1 ORDER BY created_at DESC LIMIT 50`
		args = []any{claims.UserID}
	case auth.RoleRider:
		query = `SELECT id, customer_id, restaurant_id, rider_id, status, total_paise, items, paid_at, drop_lat, drop_lng, created_at, updated_at
		         FROM orders WHERE rider_id = $1 ORDER BY created_at DESC LIMIT 50`
		args = []any{claims.UserID}
	case auth.RoleAdmin:
		query = `SELECT id, customer_id, restaurant_id, rider_id, status, total_paise, items, paid_at, drop_lat, drop_lng, created_at, updated_at
		         FROM orders ORDER BY created_at DESC LIMIT 100`
	default:
		auth.WriteError(w, http.StatusForbidden, "FORBIDDEN", "unsupported role", nil)
		return
	}

	rows, err := h.pool.Query(r.Context(), query, args...)
	if err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to list orders", nil)
		return
	}
	defer rows.Close()

	orders := make([]OrderDTO, 0)
	for rows.Next() {
		var (
			dto      OrderDTO
			rawItems []byte
		)
		if err := rows.Scan(
			&dto.ID, &dto.CustomerID, &dto.RestaurantID, &dto.RiderID,
			&dto.Status, &dto.Total, &rawItems, &dto.PaidAt,
			&dto.DropLat, &dto.DropLng, &dto.CreatedAt, &dto.UpdatedAt,
		); err != nil {
			continue
		}
		dto.Items = make([]OrderItem, 0)
		if len(rawItems) > 0 {
			_ = json.Unmarshal(rawItems, &dto.Items)
		}
		orders = append(orders, dto)
	}

	auth.WriteJSON(w, http.StatusOK, map[string]any{"orders": orders})
}

// ListRestaurants returns available restaurants and their menu items for ordering.
func (h *Handler) ListRestaurants(w http.ResponseWriter, r *http.Request) {
	rows, err := h.pool.Query(r.Context(),
		`SELECT id, name, lat, lng, prep_time_sec FROM restaurants ORDER BY created_at ASC LIMIT 50`,
	)
	if err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to list restaurants", nil)
		return
	}
	defer rows.Close()

	rests := make([]RestaurantDTO, 0)
	index := make(map[string]int)
	for rows.Next() {
		var rest RestaurantDTO
		if err := rows.Scan(&rest.ID, &rest.Name, &rest.Lat, &rest.Lng, &rest.PrepTimeSec); err != nil {
			continue
		}
		rest.Menu = make([]MenuItemDTO, 0)
		index[rest.ID] = len(rests)
		rests = append(rests, rest)
	}
	rows.Close()

	if len(rests) > 0 {
		mRows, err := h.pool.Query(r.Context(),
			`SELECT id, restaurant_id, name, price_paise, is_default FROM menu_items ORDER BY is_default DESC, name ASC`,
		)
		if err == nil {
			defer mRows.Close()
			for mRows.Next() {
				var (
					item   MenuItemDTO
					restID string
				)
				if err := mRows.Scan(&item.ID, &restID, &item.Name, &item.PricePaise, &item.IsDefault); err == nil {
					if idx, ok := index[restID]; ok {
						rests[idx].Menu = append(rests[idx].Menu, item)
					}
				}
			}
		}
	}

	auth.WriteJSON(w, http.StatusOK, map[string]any{"restaurants": rests})
}

// Pay simulates customer checkout for an unpaid PLACED order without exposing the webhook secret to the browser.
func (h *Handler) Pay(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.ClaimsFromContext(r.Context())
	orderID := chi.URLParam(r, "id")

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()

	var (
		customerID string
		status     string
		totalPaise int64
		paidAt     *time.Time
	)
	err = tx.QueryRow(r.Context(),
		`SELECT customer_id, status, total_paise, paid_at FROM orders WHERE id = $1 FOR UPDATE`,
		orderID,
	).Scan(&customerID, &status, &totalPaise, &paidAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			auth.WriteError(w, http.StatusNotFound, "NOT_FOUND", "order not found", nil)
			return
		}
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}

	if claims.Role != auth.RoleAdmin && customerID != claims.UserID {
		auth.WriteError(w, http.StatusForbidden, "FORBIDDEN", "not your order", nil)
		return
	}
	if paidAt != nil {
		auth.WriteJSON(w, http.StatusOK, map[string]any{"order_id": orderID, "paid": true, "paid_at": paidAt})
		return
	}
	if status != StatusPlaced {
		auth.WriteError(w, http.StatusConflict, "INVALID_STATE", "only PLACED orders can be paid", nil)
		return
	}

	now := time.Now().UTC()
	if _, err := tx.Exec(r.Context(),
		`INSERT INTO payment_events (event_id, order_id, amount_paise) VALUES ($1, $2, $3)`,
		"pay_ui_"+uuid.NewString(), orderID, totalPaise,
	); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to record payment", nil)
		return
	}

	if _, err := tx.Exec(r.Context(),
		`UPDATE orders SET paid_at = $1, updated_at = $1 WHERE id = $2`,
		now, orderID,
	); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to mark order paid", nil)
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "commit failed", nil)
		return
	}

	auth.WriteJSON(w, http.StatusOK, map[string]any{"order_id": orderID, "paid": true, "paid_at": now})
}
