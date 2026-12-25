package dispatch

import (
	"context"
	"math"
	"net/http"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/Saransh123344/tomato-live/internal/auth"
)

const (
	batchMaxRestDistKm = 1.5
	batchMaxDropDistKm = 3.0
)

type SurgeSnapshot struct {
	Multiplier          float64 `json:"surge_multiplier"`
	Level               string  `json:"level"`
	PendingReadyOrders  int     `json:"pending_ready_orders"`
	AvailableRiders     int     `json:"available_riders"`
	BatchedRiders       int     `json:"batched_riders"`
	ActiveBatchedOrders int     `json:"active_batched_orders"`
	BatchingPriority    bool    `json:"batching_priority"`
}

// GetSurgeStatus computes real-time demand/supply ratio and active batching stats.
func (s *Service) GetSurgeStatus(ctx context.Context) (SurgeSnapshot, error) {
	var pendingReady, availRiders, batchedRiders, activeBatched int

	_ = s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM orders WHERE status = 'READY' AND rider_id IS NULL`,
	).Scan(&pendingReady)

	_ = s.pool.QueryRow(ctx,
		`SELECT
			COUNT(*) FILTER (WHERE load < capacity),
			COUNT(*) FILTER (WHERE load >= 2)
		 FROM riders`,
	).Scan(&availRiders, &batchedRiders)

	_ = s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM orders
		 WHERE status IN ('READY', 'PICKED_UP')
		   AND rider_id IN (
			 SELECT rider_id FROM orders
			 WHERE status IN ('READY', 'PICKED_UP') AND rider_id IS NOT NULL
			 GROUP BY rider_id HAVING COUNT(*) >= 2
		   )`,
	).Scan(&activeBatched)

	denom := availRiders
	if denom < 1 {
		denom = 1
	}
	ratio := float64(pendingReady) / float64(denom)

	mult := 1.0
	level := "NORMAL"
	switch {
	case ratio >= 1.5:
		mult = 2.0
		level = "CRITICAL"
	case ratio >= 1.0:
		mult = 1.5
		level = "HIGH"
	case ratio >= 0.5:
		mult = 1.25
		level = "ELEVATED"
	}

	return SurgeSnapshot{
		Multiplier:          mult,
		Level:               level,
		PendingReadyOrders:  pendingReady,
		AvailableRiders:     availRiders,
		BatchedRiders:       batchedRiders,
		ActiveBatchedOrders: activeBatched,
		BatchingPriority:    mult >= 1.25,
	}, nil
}

// OpsSurge handles GET /api/ops/surge.
func (s *Service) OpsSurge(w http.ResponseWriter, r *http.Request) {
	snap, err := s.GetSurgeStatus(r.Context())
	if err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to compute surge status", nil)
		return
	}
	auth.WriteJSON(w, http.StatusOK, snap)
}

type scoredCandidate struct {
	riderID string
	score   float64
	batched bool
}

type activeLeg struct {
	restLat float64
	restLng float64
	dropLat float64
	dropLng float64
}

func (s *Service) rankCandidates(
	ctx context.Context,
	tx pgx.Tx,
	candidates []redis.GeoLocation,
	restLat, restLng, dropLat, dropLng float64,
	surgeMult float64,
) []scoredCandidate {
	if len(candidates) == 0 {
		return nil
	}

	ids := make([]string, 0, len(candidates))
	for _, c := range candidates {
		ids = append(ids, c.Name)
	}

	// Fetch load/capacity for candidate riders.
	type capInfo struct{ load, capacity int }
	caps := make(map[string]capInfo, len(ids))
	rows, err := tx.Query(ctx,
		`SELECT user_id, load, capacity FROM riders WHERE user_id = ANY($1) AND load < capacity`,
		ids,
	)
	if err == nil {
		for rows.Next() {
			var uid string
			var l, c int
			if err := rows.Scan(&uid, &l, &c); err == nil {
				caps[uid] = capInfo{load: l, capacity: c}
			}
		}
		rows.Close()
	}

	// Fetch active orders for riders who already carry >= 1 order to evaluate route compatibility.
	legs := make(map[string][]activeLeg)
	oRows, err := tx.Query(ctx,
		`SELECT o.rider_id, r.lat, r.lng, o.drop_lat, o.drop_lng
		 FROM orders o
		 JOIN restaurants r ON r.id = o.restaurant_id
		 WHERE o.rider_id = ANY($1) AND o.status IN ('READY', 'PICKED_UP')`,
		ids,
	)
	if err == nil {
		for oRows.Next() {
			var uid string
			var leg activeLeg
			if err := oRows.Scan(&uid, &leg.restLat, &leg.restLng, &leg.dropLat, &leg.dropLng); err == nil {
				legs[uid] = append(legs[uid], leg)
			}
		}
		oRows.Close()
	}

	ranked := make([]scoredCandidate, 0, len(caps))
	for _, c := range candidates {
		ci, ok := caps[c.Name]
		if !ok {
			continue
		}

		if ci.load == 0 {
			ranked = append(ranked, scoredCandidate{
				riderID: c.Name,
				score:   c.Dist,
				batched: false,
			})
			continue
		}

		// Rider already has load >= 1 and load < capacity: check 2-order route compatibility.
		compatible := false
		for _, leg := range legs[c.Name] {
			if haversineKm(restLat, restLng, leg.restLat, leg.restLng) <= batchMaxRestDistKm &&
				haversineKm(dropLat, dropLng, leg.dropLat, leg.dropLng) <= batchMaxDropDistKm {
				compatible = true
				break
			}
		}

		var score float64
		if compatible {
			if surgeMult >= 1.25 {
				// Surge-aware assignment: actively prioritize route-compatible batching.
				score = c.Dist * 0.6
			} else {
				score = c.Dist + 0.25
			}
		} else {
			// Penalize off-route batching, but keep as fallback so fleet never stalls.
			score = c.Dist + 5.0
		}

		ranked = append(ranked, scoredCandidate{
			riderID: c.Name,
			score:   score,
			batched: compatible,
		})
	}

	sort.Slice(ranked, func(i, j int) bool {
		return ranked[i].score < ranked[j].score
	})
	return ranked
}

func haversineKm(lat1, lng1, lat2, lng2 float64) float64 {
	const earthR = 6371.0
	dLat := (lat2 - lat1) * math.Pi / 180
	dLng := (lng2 - lng1) * math.Pi / 180
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1*math.Pi/180)*math.Cos(lat2*math.Pi/180)*
			math.Sin(dLng/2)*math.Sin(dLng/2)
	return earthR * 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}
