package dispatch

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/Saransh123344/tomato-live/internal/auth"
	"github.com/Saransh123344/tomato-live/internal/location"
)

func setupRaceEnv(t *testing.T) (*pgxpool.Pool, *redis.Client, *Service) {
	t.Helper()
	dbURL := os.Getenv("TEST_DATABASE_URL")
	redisAddr := os.Getenv("TEST_REDIS_ADDR")
	if dbURL == "" || redisAddr == "" {
		t.Skip("set TEST_DATABASE_URL and TEST_REDIS_ADDR to run dispatch race integration tests")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)

	rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
	t.Cleanup(func() { _ = rdb.Close() })

	locSvc := location.NewService(rdb, nil)
	svc := NewService(pool, locSvc, nil)
	return pool, rdb, svc
}

func seedRider(t *testing.T, pool *pgxpool.Pool, rdb *redis.Client, capacity int, lat, lng float64) string {
	t.Helper()
	ctx := context.Background()
	id := "rdr_race_" + uuid.NewString()
	_, err := pool.Exec(ctx,
		`INSERT INTO users (id, email, name, role, password_hash) VALUES ($1, $2, 'Race Rider', 'rider', 'x')`,
		id, id+"@race.local",
	)
	if err != nil {
		t.Fatalf("insert rider user: %v", err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO riders (user_id, capacity, load) VALUES ($1, $2, 0)`, id, capacity)
	if err != nil {
		t.Fatalf("insert rider: %v", err)
	}
	rdb.GeoAdd(ctx, auth.RedisKeyRidersGeo, &redis.GeoLocation{Name: id, Latitude: lat, Longitude: lng})
	rdb.ZAdd(ctx, auth.RedisKeyRidersLastSeen, redis.Z{Score: float64(time.Now().Unix()), Member: id})
	t.Cleanup(func() {
		rdb.ZRem(context.Background(), auth.RedisKeyRidersGeo, id)
		rdb.ZRem(context.Background(), auth.RedisKeyRidersLastSeen, id)
	})
	return id
}

func seedReadyOrder(t *testing.T, pool *pgxpool.Pool, lat, lng float64) (orderID string) {
	t.Helper()
	ctx := context.Background()
	custID := "cst_race_" + uuid.NewString()
	restID := "rst_race_" + uuid.NewString()
	orderID = "ord_race_" + uuid.NewString()

	_, _ = pool.Exec(ctx, `INSERT INTO users (id, email, name, role, password_hash) VALUES ($1, $2, 'C', 'customer', 'x')`, custID, custID+"@race.local")
	_, _ = pool.Exec(ctx, `INSERT INTO users (id, email, name, role, password_hash) VALUES ($1, $2, 'R', 'restaurant', 'x')`, restID, restID+"@race.local")
	_, _ = pool.Exec(ctx, `INSERT INTO restaurants (id, name, lat, lng) VALUES ($1, 'Race Kitchen', $2, $3)`, restID, lat, lng)
	_, err := pool.Exec(ctx,
		`INSERT INTO orders (id, customer_id, restaurant_id, status, total_paise, paid_at, drop_lat, drop_lng)
		 VALUES ($1, $2, $3, 'READY', 25000, now(), $4, $5)`,
		orderID, custID, restID, lat+0.005, lng+0.005,
	)
	if err != nil {
		t.Fatalf("insert order: %v", err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO jobs (kind, order_id, payload, run_at) VALUES ('dispatch', $1, '{}'::jsonb, now())`, orderID)
	if err != nil {
		t.Fatalf("insert dispatch job: %v", err)
	}
	return orderID
}

// TestRace50ParallelAccepts verifies 50 concurrent accept calls produce zero double-assignments and exact load=1.
func TestRace50ParallelAccepts(t *testing.T) {
	pool, rdb, svc := setupRaceEnv(t)
	ctx := context.Background()

	lat, lng := 12.9716, 77.5946
	riderID := seedRider(t, pool, rdb, 2, lat, lng)
	orderID := seedReadyOrder(t, pool, lat, lng)

	if _, err := svc.ProcessOneJob(ctx); err != nil {
		t.Fatalf("ProcessOneJob: %v", err)
	}

	var offerID string
	if err := pool.QueryRow(ctx, `SELECT id FROM offers WHERE order_id = $1 AND status = 'PENDING'`, orderID).Scan(&offerID); err != nil {
		t.Fatalf("expected pending offer: %v", err)
	}

	var wg sync.WaitGroup
	var okCount atomic.Int32
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, status, _, _ := svc.AcceptOfferCore(ctx, riderID, offerID)
			if status == 200 && res != nil && res.Status == "ACCEPTED" {
				okCount.Add(1)
			}
		}()
	}
	wg.Wait()

	if okCount.Load() != 50 {
		t.Fatalf("expected idempotent 200 for all 50 same-rider calls, got %d", okCount.Load())
	}

	var load int
	_ = pool.QueryRow(ctx, `SELECT load FROM riders WHERE user_id = $1`, riderID).Scan(&load)
	if load != 1 {
		t.Fatalf("expected rider load == 1, got %d", load)
	}
}

// TestRaceExpiryVsAccept verifies that racing expiry against accept leaves the system consistent.
func TestRaceExpiryVsAccept(t *testing.T) {
	pool, rdb, svc := setupRaceEnv(t)
	svc.WithOfferTTL(150 * time.Millisecond)
	ctx := context.Background()

	lat, lng := 19.0760, 72.8777
	r1 := seedRider(t, pool, rdb, 1, lat, lng)
	r2 := seedRider(t, pool, rdb, 1, lat+0.01, lng+0.01)
	orderID := seedReadyOrder(t, pool, lat, lng)

	if _, err := svc.ProcessOneJob(ctx); err != nil {
		t.Fatalf("dispatch job: %v", err)
	}
	var offerID string
	_ = pool.QueryRow(ctx, `SELECT id FROM offers WHERE order_id = $1 AND rider_id = $2`, orderID, r1).Scan(&offerID)

	time.Sleep(155 * time.Millisecond)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _, _, _ = svc.AcceptOfferCore(ctx, r1, offerID)
	}()
	go func() {
		defer wg.Done()
		_, _ = svc.ProcessOneJob(ctx)
	}()
	wg.Wait()

	var acceptedCount int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM offers WHERE order_id = $1 AND status = 'ACCEPTED'`, orderID).Scan(&acceptedCount)
	if acceptedCount > 1 {
		t.Fatalf("double assignment detected: %d accepted offers", acceptedCount)
	}
	var load1, load2 int
	_ = pool.QueryRow(ctx, `SELECT load FROM riders WHERE user_id = $1`, r1).Scan(&load1)
	_ = pool.QueryRow(ctx, `SELECT load FROM riders WHERE user_id = $1`, r2).Scan(&load2)
	if load1 < 0 || load1 > 1 || load2 < 0 || load2 > 1 {
		t.Fatalf("capacity invariant violated: r1=%d r2=%d", load1, load2)
	}
}
