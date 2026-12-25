package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Saransh123344/tomato-live/internal/auth"
	"github.com/Saransh123344/tomato-live/internal/location"
	"github.com/Saransh123344/tomato-live/internal/order"
)

const (
	AvgRiderSpeedKmh = 25.0 // urban scooter average
	HeartbeatPeriod  = 15 * time.Second
)

type TrackEvent struct {
	Type       string   `json:"type"`
	OrderID    string   `json:"order_id"`
	Status     string   `json:"status"`
	RiderID    *string  `json:"rider_id,omitempty"`
	RiderLat   *float64 `json:"rider_lat,omitempty"`
	RiderLng   *float64 `json:"rider_lng,omitempty"`
	ETASeconds int      `json:"eta_seconds"`
	UpdatedAt  string   `json:"updated_at"`
}

type Hub struct {
	pool *pgxpool.Pool
	loc  *location.Service

	mu   sync.RWMutex
	subs map[string]map[chan TrackEvent]struct{}
}

func NewHub(pool *pgxpool.Pool, loc *location.Service) *Hub {
	return &Hub{
		pool: pool,
		loc:  loc,
		subs: make(map[string]map[chan TrackEvent]struct{}),
	}
}

func (h *Hub) subscribe(orderID string) chan TrackEvent {
	ch := make(chan TrackEvent, 16)
	h.mu.Lock()
	if h.subs[orderID] == nil {
		h.subs[orderID] = make(map[chan TrackEvent]struct{})
	}
	h.subs[orderID][ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *Hub) unsubscribe(orderID string, ch chan TrackEvent) {
	h.mu.Lock()
	if m, ok := h.subs[orderID]; ok {
		delete(m, ch)
		if len(m) == 0 {
			delete(h.subs, orderID)
		}
	}
	h.mu.Unlock()
	close(ch)
}

func (h *Hub) publish(orderID string, ev TrackEvent) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subs[orderID] {
		select {
		case ch <- ev:
		default: // drop slow consumer frame rather than blocking hub
		}
	}
}

// HaversineKm returns the great-circle distance in kilometers.
func HaversineKm(lat1, lng1, lat2, lng2 float64) float64 {
	const earthR = 6371.0
	dLat := (lat2 - lat1) * math.Pi / 180.0
	dLng := (lng2 - lng1) * math.Pi / 180.0
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*math.Pi/180.0)*math.Cos(lat2*math.Pi/180.0)*
			math.Sin(dLng/2)*math.Sin(dLng/2)
	return earthR * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// ComputeETASeconds estimates remaining delivery seconds based on current status and coordinates.
func ComputeETASeconds(status string, prepSec int, restLat, restLng, dropLat, dropLng float64, riderLat, riderLng *float64) int {
	if status == order.StatusDelivered || status == order.StatusCancelled {
		return 0
	}
	travelSec := func(km float64) int {
		s := int(math.Round((km / AvgRiderSpeedKmh) * 3600.0))
		if s < 60 {
			return 60
		}
		return s
	}

	restToDrop := travelSec(HaversineKm(restLat, restLng, dropLat, dropLng))

	switch status {
	case order.StatusPlaced:
		return prepSec + 180 + restToDrop
	case order.StatusAccepted:
		return prepSec + 120 + restToDrop
	case order.StatusReady:
		if riderLat != nil && riderLng != nil {
			toRest := travelSec(HaversineKm(*riderLat, *riderLng, restLat, restLng))
			return toRest + 60 + restToDrop
		}
		return 240 + restToDrop
	case order.StatusPickedUp:
		if riderLat != nil && riderLng != nil {
			return travelSec(HaversineKm(*riderLat, *riderLng, dropLat, dropLng))
		}
		return restToDrop
	default:
		return restToDrop
	}
}

// Snapshot builds the current live tracking state + ETA for an order from Postgres + Redis.
func (h *Hub) Snapshot(ctx context.Context, orderID, evType string) (*TrackEvent, error) {
	var (
		status           string
		riderID          *string
		dropLat, dropLng float64
		restLat, restLng float64
		prepSec          int
	)
	err := h.pool.QueryRow(ctx,
		`SELECT o.status, o.rider_id, o.drop_lat, o.drop_lng, r.lat, r.lng, r.prep_time_sec
		 FROM orders o
		 JOIN restaurants r ON r.id = o.restaurant_id
		 WHERE o.id = $1`,
		orderID,
	).Scan(&status, &riderID, &dropLat, &dropLng, &restLat, &restLng, &prepSec)
	if err != nil {
		return nil, err
	}

	var rLat, rLng *float64
	if riderID != nil && h.loc != nil {
		if lat, lng, ok := h.loc.GetRiderLocation(ctx, *riderID); ok {
			rLat, rLng = &lat, &lng
		}
	}

	eta := ComputeETASeconds(status, prepSec, restLat, restLng, dropLat, dropLng, rLat, rLng)
	return &TrackEvent{
		Type:       evType,
		OrderID:    orderID,
		Status:     status,
		RiderID:    riderID,
		RiderLat:   rLat,
		RiderLng:   rLng,
		ETASeconds: eta,
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
	}, nil
}

// OnOrderStatus is wired into order.Handler.
func (h *Hub) OnOrderStatus(orderID, _ string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if snap, err := h.Snapshot(ctx, orderID, "status_update"); err == nil {
		h.publish(orderID, *snap)
	}
}

// OnRiderAssigned is wired into dispatch.Service.
func (h *Hub) OnRiderAssigned(orderID, _ string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if snap, err := h.Snapshot(ctx, orderID, "rider_assigned"); err == nil {
		h.publish(orderID, *snap)
	}
}

// OnRiderPing is wired into location.Service and pushes live coords + ETA to all active orders for that rider.
func (h *Hub) OnRiderPing(riderID string, lat, lng float64) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	rows, err := h.pool.Query(ctx,
		`SELECT o.id, o.status, o.drop_lat, o.drop_lng, r.lat, r.lng, r.prep_time_sec
		 FROM orders o
		 JOIN restaurants r ON r.id = o.restaurant_id
		 WHERE o.rider_id = $1 AND o.status IN ('READY', 'PICKED_UP')`,
		riderID,
	)
	if err != nil {
		return
	}
	defer rows.Close()

	for rows.Next() {
		var (
			orderID, status  string
			dropLat, dropLng float64
			restLat, restLng float64
			prepSec          int
		)
		if err := rows.Scan(&orderID, &status, &dropLat, &dropLng, &restLat, &restLng, &prepSec); err != nil {
			continue
		}
		rid := riderID
		la, ln := lat, lng
		eta := ComputeETASeconds(status, prepSec, restLat, restLng, dropLat, dropLng, &la, &ln)
		h.publish(orderID, TrackEvent{
			Type:       "location_update",
			OrderID:    orderID,
			Status:     status,
			RiderID:    &rid,
			RiderLat:   &la,
			RiderLng:   &ln,
			ETASeconds: eta,
			UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
		})
	}
}

// TrackOrder handles GET /api/orders/:id/track (SSE).
func (h *Hub) TrackOrder(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.ClaimsFromContext(r.Context())
	orderID := chi.URLParam(r, "id")

	var customerID, restaurantID string
	var riderID *string
	err := h.pool.QueryRow(r.Context(),
		`SELECT customer_id, restaurant_id, rider_id FROM orders WHERE id = $1`,
		orderID,
	).Scan(&customerID, &restaurantID, &riderID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			auth.WriteError(w, http.StatusNotFound, "ORDER_NOT_FOUND", "order not found", nil)
			return
		}
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}

	allowed := claims.Role == auth.RoleAdmin ||
		customerID == claims.UserID ||
		restaurantID == claims.UserID ||
		(riderID != nil && *riderID == claims.UserID)
	if !allowed {
		auth.WriteError(w, http.StatusForbidden, "FORBIDDEN", "not allowed to track this order", nil)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		auth.WriteError(w, http.StatusInternalServerError, "SSE_UNSUPPORTED", "streaming unsupported", nil)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := h.subscribe(orderID)
	defer h.unsubscribe(orderID, ch)

	writeEvent := func(ev TrackEvent) {
		b, _ := json.Marshal(ev)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, b)
		flusher.Flush()
	}

	if snap, err := h.Snapshot(r.Context(), orderID, "snapshot"); err == nil {
		writeEvent(*snap)
	}

	heartbeat := time.NewTicker(HeartbeatPeriod)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			writeEvent(ev)
		case <-heartbeat.C:
			_, _ = fmt.Fprint(w, ": heartbeat\n\n")
			flusher.Flush()
		}
	}
}
