package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Saransh123344/tomato-live/internal/auth"
	"github.com/Saransh123344/tomato-live/internal/location"
	"github.com/Saransh123344/tomato-live/internal/order"
)

const (
	DefaultOfferTTL     = 30 * time.Second
	DefaultPollInterval = 150 * time.Millisecond
	DefaultWorkerCount  = 4
	RetryBackoff        = 2 * time.Second
	MaxDispatchAttempts = 60
)

type AssignHook func(orderID, riderID string)

type Service struct {
	pool         *pgxpool.Pool
	loc          *location.Service
	offerTTL     time.Duration
	pollInterval time.Duration
	workers      int
	onAssign     AssignHook
}

func NewService(pool *pgxpool.Pool, loc *location.Service, onAssign AssignHook) *Service {
	return &Service{
		pool:         pool,
		loc:          loc,
		offerTTL:     DefaultOfferTTL,
		pollInterval: DefaultPollInterval,
		workers:      DefaultWorkerCount,
		onAssign:     onAssign,
	}
}

func (s *Service) WithOfferTTL(d time.Duration) *Service {
	s.offerTTL = d
	return s
}

func (s *Service) StartWorkers(ctx context.Context) {
	for i := 0; i < s.workers; i++ {
		workerID := i + 1
		go s.runWorker(ctx, workerID)
	}
}

func (s *Service) runWorker(ctx context.Context, workerID int) {
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()

	for {
		// Drain ready jobs immediately without waiting for the next tick.
		for {
			if ctx.Err() != nil {
				return
			}
			processed, err := s.ProcessOneJob(ctx)
			if err != nil {
				slog.Warn("dispatch worker job error", "worker", workerID, "err", err)
				break
			}
			if !processed {
				break
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type expirePayload struct {
	OfferID string `json:"offer_id"`
}

// ProcessOneJob claims a single due job using FOR UPDATE SKIP LOCKED and processes it.
func (s *Service) ProcessOneJob(ctx context.Context) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	var (
		jobID    int64
		kind     string
		orderID  string
		payload  []byte
		attempts int
	)
	
	err = tx.QueryRow(ctx,
		`SELECT id, kind, order_id, payload, attempts
		 FROM jobs
		 WHERE status = 'PENDING' AND run_at <= now()
		 ORDER BY run_at ASC, id ASC
		 FOR UPDATE SKIP LOCKED
		 LIMIT 1`,
	).Scan(&jobID, &kind, &orderID, &payload, &attempts)
	
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}

	switch kind {
	case "dispatch":
		err = s.handleDispatch(ctx, tx, jobID, orderID, attempts)
	case "expire_offer":
		var p expirePayload
		_ = json.Unmarshal(payload, &p)
		err = s.handleExpireOffer(ctx, tx, jobID, orderID, p.OfferID)
	default:
		_, err = tx.Exec(ctx, `UPDATE jobs SET status = 'FAILED' WHERE id = $1`, jobID)
	}
	if err != nil {
		return true, err
	}

	if err := tx.Commit(ctx); err != nil {
		return true, err
	}
	return true, nil
}

func (s *Service) handleDispatch(ctx context.Context, tx pgx.Tx, jobID int64, orderID string, attempts int) error {
	// 1. Lock order first (strict lock order: order -> offer -> rider).
	var status, restaurantID string
	var riderID *string
	var dropLat, dropLng float64
	err := tx.QueryRow(ctx,
		`SELECT status, restaurant_id, rider_id, drop_lat, drop_lng FROM orders WHERE id = $1 FOR UPDATE`,
		orderID,
	).Scan(&status, &restaurantID, &riderID, &dropLat, &dropLng)
	if err != nil {
		_, _ = tx.Exec(ctx, `UPDATE jobs SET status = 'DONE' WHERE id = $1`, jobID)
		return nil
	}

	// Order no longer needs dispatch.
	if status != order.StatusReady || riderID != nil {
		_, err = tx.Exec(ctx, `UPDATE jobs SET status = 'DONE' WHERE id = $1`, jobID)
		return err
	}

	// Already has an active PENDING offer.
	var hasPending bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM offers WHERE order_id = $1 AND status = 'PENDING')`,
		orderID,
	).Scan(&hasPending); err != nil {
		return err
	}
	if hasPending {
		_, err = tx.Exec(ctx, `UPDATE jobs SET status = 'DONE' WHERE id = $1`, jobID)
		return err
	}

	// Fetch restaurant coordinates.
	var restLat, restLng float64
	if err := tx.QueryRow(ctx,
		`SELECT lat, lng FROM restaurants WHERE id = $1`, restaurantID,
	).Scan(&restLat, &restLng); err != nil {
		return err
	}

	// Riders who already missed an offer for this order (avoid immediate re-offer).
	excluded := make(map[string]struct{})
	rows, err := tx.Query(ctx,
		`SELECT rider_id FROM offers WHERE order_id = $1 AND status IN ('PENDING', 'EXPIRED')`,
		orderID,
	)
	if err != nil {
		return err
	}
	for rows.Next() {
		var rid string
		if err := rows.Scan(&rid); err == nil {
			excluded[rid] = struct{}{}
		}
	}
	rows.Close()

	// Surge-aware search radius: widen radius under surge to capture more candidates.
	surge, _ := s.GetSurgeStatus(ctx)
	initialRadiusKm := 10.0
	if surge.Multiplier >= 1.25 {
		initialRadiusKm = 20.0
	}

	// Find nearest online riders in Redis GEO (expand to 50 km if none found).
	candidates, err := s.loc.NearestRiders(ctx, restLat, restLng, initialRadiusKm, 250)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		candidates, err = s.loc.NearestRiders(ctx, restLat, restLng, 50, 250)
		if err != nil {
			return err
		}
	}

	// Rank candidates using distance, route-compatible 2-order batching, and surge priority.
	ranked := s.rankCandidates(ctx, tx, candidates, restLat, restLng, dropLat, dropLng, surge.Multiplier)

	// First pass: prefer riders not previously expired on this order; second pass: fallback if none left.
	chosenRider := ""
	for pass := 0; pass < 2 && chosenRider == ""; pass++ {
		for _, cand := range ranked {
			if pass == 0 {
				if _, skip := excluded[cand.riderID]; skip {
					continue
				}
			} else {
				if _, wasExcluded := excluded[cand.riderID]; !wasExcluded {
					continue
				}
			}

			// Lock rider row & reserve 1 capacity slot atomically.
			var reserved string
			err := tx.QueryRow(ctx,
				`UPDATE riders SET load = load + 1
				 WHERE user_id = $1 AND load < capacity
				 RETURNING user_id`,
				cand.riderID,
			).Scan(&reserved)
			if err == nil && reserved != "" {
				chosenRider = reserved
				break
			}
		}
	}

	if chosenRider == "" {
		// No free rider right now: reschedule with backoff.
		if attempts+1 >= MaxDispatchAttempts {
			_, err = tx.Exec(ctx, `UPDATE jobs SET status = 'FAILED', attempts = attempts + 1 WHERE id = $1`, jobID)
			return err
		}
		_, err = tx.Exec(ctx,
			`UPDATE jobs SET run_at = now() + $1::interval, attempts = attempts + 1 WHERE id = $2`,
			RetryBackoff.String(), jobID,
		)
		return err
	}

	offerID := "off_" + uuid.NewString()
	expiresAt := time.Now().UTC().Add(s.offerTTL)

	if _, err := tx.Exec(ctx,
		`INSERT INTO offers (id, order_id, rider_id, status, expires_at)
		 VALUES ($1, $2, $3, 'PENDING', $4)`,
		offerID, orderID, chosenRider, expiresAt,
	); err != nil {
		return err
	}

	expPayload, _ := json.Marshal(expirePayload{OfferID: offerID})
	if _, err := tx.Exec(ctx,
		`INSERT INTO jobs (kind, order_id, payload, run_at)
		 VALUES ('expire_offer', $1, $2, $3)`,
		orderID, expPayload, expiresAt,
	); err != nil {
		return err
	}

	_, err = tx.Exec(ctx, `UPDATE jobs SET status = 'DONE' WHERE id = $1`, jobID)
	return err
}

func (s *Service) handleExpireOffer(ctx context.Context, tx pgx.Tx, jobID int64, orderID, offerID string) error {
	// 1. Lock order first (order -> offer -> rider).
	var orderStatus string
	var assignedRider *string
	err := tx.QueryRow(ctx,
		`SELECT status, rider_id FROM orders WHERE id = $1 FOR UPDATE`,
		orderID,
	).Scan(&orderStatus, &assignedRider)
	if err != nil {
		_, _ = tx.Exec(ctx, `UPDATE jobs SET status = 'DONE' WHERE id = $1`, jobID)
		return nil
	}

	// 2. Lock offer second.
	var offerStatus, riderID string
	var expiresAt time.Time
	err = tx.QueryRow(ctx,
		`SELECT status, rider_id, expires_at FROM offers WHERE id = $1 AND order_id = $2 FOR UPDATE`,
		offerID, orderID,
	).Scan(&offerStatus, &riderID, &expiresAt)
	if err != nil || offerStatus != "PENDING" {
		_, err = tx.Exec(ctx, `UPDATE jobs SET status = 'DONE' WHERE id = $1`, jobID)
		return err
	}

	// Guard against premature execution.
	if time.Now().UTC().Before(expiresAt) {
		_, err = tx.Exec(ctx, `UPDATE jobs SET run_at = $1 WHERE id = $2`, expiresAt, jobID)
		return err
	}

	if _, err := tx.Exec(ctx,
		`UPDATE offers SET status = 'EXPIRED', updated_at = now() WHERE id = $1`,
		offerID,
	); err != nil {
		return err
	}

	// 3. Lock rider third and release reserved capacity slot.
	if _, err := tx.Exec(ctx,
		`UPDATE riders SET load = GREATEST(load - 1, 0) WHERE user_id = $1`,
		riderID,
	); err != nil {
		return err
	}

	// Move to next rider immediately if order is still READY and unassigned.
	if orderStatus == order.StatusReady && assignedRider == nil {
		if _, err := tx.Exec(ctx,
			`INSERT INTO jobs (kind, order_id, payload, run_at) VALUES ('dispatch', $1, '{}'::jsonb, now())`,
			orderID,
		); err != nil {
			return err
		}
	}

	_, err = tx.Exec(ctx, `UPDATE jobs SET status = 'DONE' WHERE id = $1`, jobID)
	return err
}

// --- HTTP Handlers ---

type OfferDTO struct {
	OfferID   string    `json:"offer_id"`
	OrderID   string    `json:"order_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ListRiderOffers handles GET /api/riders/:id/offers.
func (s *Service) ListRiderOffers(w http.ResponseWriter, r *http.Request) {
	riderID := chi.URLParam(r, "id")
	rows, err := s.pool.Query(r.Context(),
		`SELECT id, order_id, expires_at
		 FROM offers
		 WHERE rider_id = $1 AND status = 'PENDING' AND expires_at > now()
		 ORDER BY created_at ASC`,
		riderID,
	)
	if err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}
	defer rows.Close()

	offers := make([]OfferDTO, 0)
	for rows.Next() {
		var o OfferDTO
		if err := rows.Scan(&o.OfferID, &o.OrderID, &o.ExpiresAt); err == nil {
			offers = append(offers, o)
		}
	}

	auth.WriteJSON(w, http.StatusOK, map[string]any{
		"offers": offers,
	})
}

// AcceptOffer handles POST /api/riders/:id/offers/:offerId/accept.
func (s *Service) AcceptOffer(w http.ResponseWriter, r *http.Request) {
	riderID := chi.URLParam(r, "id")
	offerID := chi.URLParam(r, "offerId")

	res, statusCode, code, msg := s.AcceptOfferCore(r.Context(), riderID, offerID)
	if code != "" {
		auth.WriteError(w, statusCode, code, msg, nil)
		return
	}
	auth.WriteJSON(w, statusCode, res)
}

type AcceptResult struct {
	OfferID string `json:"offer_id"`
	OrderID string `json:"order_id"`
	RiderID string `json:"rider_id"`
	Status  string `json:"status"`
}

func (s *Service) AcceptOfferCore(ctx context.Context, riderID, offerID string) (*AcceptResult, int, string, string) {
	// Resolve immutable order_id so we can lock orders FIRST (order -> offer -> rider).
	var orderID string
	err := s.pool.QueryRow(ctx, `SELECT order_id FROM offers WHERE id = $1`, offerID).Scan(&orderID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, http.StatusNotFound, "OFFER_NOT_FOUND", "offer not found"
		}
		return nil, http.StatusInternalServerError, "INTERNAL_ERROR", "db error"
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, http.StatusInternalServerError, "INTERNAL_ERROR", "db error"
	}
	defer tx.Rollback(ctx)

	// 1. Lock order first.
	var orderStatus string
	var assignedRider *string
	if err := tx.QueryRow(ctx,
		`SELECT status, rider_id FROM orders WHERE id = $1 FOR UPDATE`,
		orderID,
	).Scan(&orderStatus, &assignedRider); err != nil {
		return nil, http.StatusNotFound, "ORDER_NOT_FOUND", "order not found"
	}

	// 2. Lock offer second.
	var offerRiderID, offerStatus string
	var expiresAt time.Time
	if err := tx.QueryRow(ctx,
		`SELECT rider_id, status, expires_at FROM offers WHERE id = $1 FOR UPDATE`,
		offerID,
	).Scan(&offerRiderID, &offerStatus, &expiresAt); err != nil {
		return nil, http.StatusNotFound, "OFFER_NOT_FOUND", "offer not found"
	}

	if offerRiderID != riderID {
		return nil, http.StatusForbidden, "FORBIDDEN", "offer does not belong to this rider"
	}

	// Idempotent re-accept by the same rider.
	if offerStatus == "ACCEPTED" && assignedRider != nil && *assignedRider == riderID {
		_ = tx.Commit(ctx)
		return &AcceptResult{OfferID: offerID, OrderID: orderID, RiderID: riderID, Status: "ACCEPTED"}, http.StatusOK, "", ""
	}

	if offerStatus != "PENDING" {
		return nil, http.StatusConflict, "OFFER_EXPIRED", "offer is no longer pending"
	}

	// Handle accept arriving after timeout before expiry worker ran.
	if time.Now().UTC().After(expiresAt) {
		_, _ = tx.Exec(ctx, `UPDATE offers SET status = 'EXPIRED', updated_at = now() WHERE id = $1`, offerID)
		_, _ = tx.Exec(ctx, `UPDATE riders SET load = GREATEST(load - 1, 0) WHERE user_id = $1`, riderID)
		if orderStatus == order.StatusReady && assignedRider == nil {
			_, _ = tx.Exec(ctx, `INSERT INTO jobs (kind, order_id, payload, run_at) VALUES ('dispatch', $1, '{}'::jsonb, now())`, orderID)
		}
		_ = tx.Commit(ctx)
		return nil, http.StatusConflict, "OFFER_EXPIRED", "offer expired before acceptance"
	}

	if orderStatus != order.StatusReady || assignedRider != nil {
		return nil, http.StatusConflict, "ORDER_UNAVAILABLE", "order is no longer available for assignment"
	}

	if _, err := tx.Exec(ctx,
		`UPDATE offers SET status = 'ACCEPTED', updated_at = now() WHERE id = $1`,
		offerID,
	); err != nil {
		return nil, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to accept offer"
	}

	if _, err := tx.Exec(ctx,
		`UPDATE orders SET rider_id = $1, updated_at = now() WHERE id = $2`,
		riderID, orderID,
	); err != nil {
		return nil, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to assign rider"
	}

	_, _ = tx.Exec(ctx,
		`INSERT INTO order_events (order_id, from_status, to_status, actor_id, actor_role)
		 VALUES ($1, $2, 'ASSIGNED', $3, 'rider')`,
		orderID, orderStatus, riderID,
	)

	if err := tx.Commit(ctx); err != nil {
		return nil, http.StatusInternalServerError, "INTERNAL_ERROR", "commit failed"
	}

	if s.onAssign != nil {
		s.onAssign(orderID, riderID)
	}

	return &AcceptResult{OfferID: offerID, OrderID: orderID, RiderID: riderID, Status: "ACCEPTED"}, http.StatusOK, "", ""
}
