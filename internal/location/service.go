package location

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"

	"github.com/Saransh123344/tomato-live/internal/auth"
)

const (
	OfflineTTL    = 60 * time.Second
	SweepInterval = 10 * time.Second
)

type PingHook func(riderID string, lat, lng float64)

type Service struct {
	rdb    *redis.Client
	onPing PingHook
}

func NewService(rdb *redis.Client, onPing PingHook) *Service {
	return &Service{rdb: rdb, onPing: onPing}
}

type pingReq struct {
	Lat      *float64 `json:"lat"`
	Lng      *float64 `json:"lng"`
	Heading  float64  `json:"heading"`
	SpeedMPS float64  `json:"speed_mps"`
}

func ValidateCoords(lat, lng float64) bool {
	return lat >= -90 && lat <= 90 && lng >= -180 && lng <= 180
}

func (s *Service) UpdateLocation(w http.ResponseWriter, r *http.Request) {
	riderID := chi.URLParam(r, "id")
	var req pingReq
	if err := auth.DecodeJSON(r, &req); err != nil {
		auth.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "invalid request body", nil)
		return
	}
	if req.Lat == nil || req.Lng == nil || !ValidateCoords(*req.Lat, *req.Lng) {
		auth.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "valid lat (-90..90) and lng (-180..180) are required", nil)
		return
	}

	nowSec := time.Now().Unix()
	metaKey := "rider:meta:" + riderID
	pipe := s.rdb.Pipeline()
	pipe.GeoAdd(r.Context(), auth.RedisKeyRidersGeo, &redis.GeoLocation{
		Name:      riderID,
		Longitude: *req.Lng,
		Latitude:  *req.Lat,
	})
	pipe.ZAdd(r.Context(), auth.RedisKeyRidersLastSeen, redis.Z{
		Score:  float64(nowSec),
		Member: riderID,
	})
	pipe.HSet(r.Context(), metaKey,
		"lat", strconv.FormatFloat(*req.Lat, 'f', 6, 64),
		"lng", strconv.FormatFloat(*req.Lng, 'f', 6, 64),
		"updated_at", nowSec,
	)
	pipe.Expire(r.Context(), metaKey, 2*OfflineTTL)
	if _, err := pipe.Exec(r.Context()); err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "REDIS_ERROR", "failed to store location", nil)
		return
	}

	if s.onPing != nil {
		s.onPing(riderID, *req.Lat, *req.Lng)
	}

	auth.WriteJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"rider_id": riderID,
		"lat":      *req.Lat,
		"lng":      *req.Lng,
	})
}

// NearestRiders returns rider IDs within radiusKm sorted nearest-first.
func (s *Service) NearestRiders(ctx context.Context, lat, lng, radiusKm float64, limit int) ([]redis.GeoLocation, error) {
	return s.rdb.GeoSearchLocation(ctx, auth.RedisKeyRidersGeo, &redis.GeoSearchLocationQuery{
		GeoSearchQuery: redis.GeoSearchQuery{
			Longitude:  lng,
			Latitude:   lat,
			Radius:     radiusKm,
			RadiusUnit: "km",
			Sort:       "ASC",
			Count:      limit,
		},
		WithCoord: true,
		WithDist:  true,
	}).Result()
}

// StartSweeper removes riders silent for >60s from Redis GEO.
func (s *Service) StartSweeper(ctx context.Context) {
	ticker := time.NewTicker(SweepInterval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.SweepOffline(ctx); err != nil {
					slog.Warn("offline rider sweep failed", "err", err)
				}
			}
		}
	}()
}

func (s *Service) SweepOffline(ctx context.Context) error {
	cutoff := float64(time.Now().Add(-OfflineTTL).Unix())
	stale, err := s.rdb.ZRangeByScore(ctx, auth.RedisKeyRidersLastSeen, &redis.ZRangeBy{
		Min: "-inf",
		Max: fmt.Sprintf("%.0f", cutoff),
	}).Result()
	if err != nil || len(stale) == 0 {
		return err
	}

	members := make([]any, len(stale))
	for i, id := range stale {
		members[i] = id
	}
	pipe := s.rdb.Pipeline()
	pipe.ZRem(ctx, auth.RedisKeyRidersGeo, members...)
	pipe.ZRem(ctx, auth.RedisKeyRidersLastSeen, members...)
	_, err = pipe.Exec(ctx)
	return err
}
// GetRiderLocation fetches the rider's latest coordinates from Redis GEO.
func (s *Service) GetRiderLocation(ctx context.Context, riderID string) (lat, lng float64, ok bool) {
	pos, err := s.rdb.GeoPos(ctx, auth.RedisKeyRidersGeo, riderID).Result()
	if err != nil || len(pos) == 0 || pos[0] == nil {
		return 0, 0, false
	}
	return pos[0].Latitude, pos[0].Longitude, true
}
