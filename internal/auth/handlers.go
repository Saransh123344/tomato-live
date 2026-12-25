package auth

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

const (
	RedisKeyRidersGeo      = "riders:geo"
	RedisKeyRidersLastSeen = "riders:last_seen"
)

type Handler struct {
	pool        *pgxpool.Pool
	rdb         *redis.Client
	jwt         *JWTManager
	validate    *validator.Validate
	evalEnabled bool
	evalHash    string
}

func NewHandler(pool *pgxpool.Pool, rdb *redis.Client, jwtMgr *JWTManager, evalEnabled bool) *Handler {
	// Pre-hash once so bulk /api/eval/actors calls do not burn CPU on 100+ bcrypt hashes.
	h, _ := bcrypt.GenerateFromPassword([]byte("eval-actor-pass"), bcrypt.MinCost)
	return &Handler{
		pool:        pool,
		rdb:         rdb,
		jwt:         jwtMgr,
		validate:    validator.New(),
		evalEnabled: evalEnabled,
		evalHash:    string(h),
	}
}

type registerReq struct {
	Email    string   `json:"email" validate:"required,email"`
	Password string   `json:"password" validate:"required,min=6"`
	Name     string   `json:"name" validate:"required,min=1"`
	Role     string   `json:"role" validate:"required,oneof=customer restaurant rider admin"`
	Lat      *float64 `json:"lat"`
	Lng      *float64 `json:"lng"`
	Capacity int      `json:"capacity"`
}

type loginReq struct {
	Email    string `json:"email" validate:"required,email"`
	Password string `json:"password" validate:"required"`
}

type userDTO struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
}

func (h *Handler) Register(w http.ResponseWriter, r *http.Request) {
	var req registerReq
	if err := DecodeJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "INVALID_JSON", "invalid request body", nil)
		return
	}
	req.Email = strings.TrimSpace(strings.ToLower(req.Email))
	if err := h.validate.Struct(req); err != nil {
		WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "validation failed", map[string]any{"error": err.Error()})
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to hash password", nil)
		return
	}

	lat, lng := 28.6139, 77.2090
	if req.Lat != nil {
		lat = *req.Lat
	}
	if req.Lng != nil {
		lng = *req.Lng
	}
	capVal := req.Capacity
	if capVal <= 0 {
		capVal = 2
	}

	userID := "usr_" + uuid.NewString()
	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	_, err = tx.Exec(r.Context(),
		`INSERT INTO users (id, email, name, role, password_hash, default_lat, default_lng)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		userID, req.Email, req.Name, req.Role, string(hash), lat, lng,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			WriteError(w, http.StatusConflict, "EMAIL_EXISTS", "email already registered", nil)
			return
		}
		WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to create user", nil)
		return
	}

	switch req.Role {
	case RoleRestaurant:
		if _, err := tx.Exec(r.Context(),
			`INSERT INTO restaurants (id, name, lat, lng) VALUES ($1, $2, $3, $4)`,
			userID, req.Name, lat, lng,
		); err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to create restaurant", nil)
			return
		}
		if _, err := tx.Exec(r.Context(),
			`INSERT INTO menu_items (id, restaurant_id, name, price_paise, is_default)
			 VALUES ($1, $2, $3, $4, true)`,
			"item_"+uuid.NewString(), userID, "Blocky Tomato Combo", 25000,
		); err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to create default menu item", nil)
			return
		}
	case RoleRider:
		if _, err := tx.Exec(r.Context(),
			`INSERT INTO riders (user_id, capacity, load) VALUES ($1, $2, 0)`,
			userID, capVal,
		); err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to create rider", nil)
			return
		}
	}

	if err := tx.Commit(r.Context()); err != nil {
		WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "commit failed", nil)
		return
	}

	token, err := h.jwt.Sign(userID, req.Role, req.Email)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to sign token", nil)
		return
	}

	WriteJSON(w, http.StatusCreated, map[string]any{
		"user":  userDTO{ID: userID, Email: req.Email, Name: req.Name, Role: req.Role},
		"token": token,
	})
}

func (h *Handler) Login(w http.ResponseWriter, r *http.Request) {
	var req loginReq
	if err := DecodeJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "INVALID_JSON", "invalid request body", nil)
		return
	}
	req.Email = strings.TrimSpace(strings.ToLower(req.Email))
	if err := h.validate.Struct(req); err != nil {
		WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "validation failed", map[string]any{"error": err.Error()})
		return
	}

	var u userDTO
	var hash string
	err := h.pool.QueryRow(r.Context(),
		`SELECT id, email, name, role, password_hash FROM users WHERE email = $1`,
		req.Email,
	).Scan(&u.ID, &u.Email, &u.Name, &u.Role, &hash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			WriteError(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "invalid email or password", nil)
			return
		}
		WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(req.Password)); err != nil {
		WriteError(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "invalid email or password", nil)
		return
	}

	token, err := h.jwt.Sign(u.ID, u.Role, u.Email)
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to sign token", nil)
		return
	}

	WriteJSON(w, http.StatusOK, map[string]any{
		"user":  u,
		"token": token,
	})
}

func (h *Handler) Me(w http.ResponseWriter, r *http.Request) {
	claims, _ := ClaimsFromContext(r.Context())
	WriteJSON(w, http.StatusOK, map[string]any{
		"id":    claims.UserID,
		"role":  claims.Role,
		"email": claims.Email,
	})
}

// --- Eval test hook ---

type evalActorsReq struct {
	Riders        int `json:"riders"`
	Restaurants   int `json:"restaurants"`
	Customers     int `json:"customers"`
	RiderCapacity int `json:"rider_capacity"`
	Near          *struct {
		Lat float64 `json:"lat"`
		Lng float64 `json:"lng"`
	} `json:"near"`
}

type evalRiderOut struct {
	ID       string `json:"id"`
	Token    string `json:"token"`
	Capacity int    `json:"capacity"`
}

type evalActorOut struct {
	ID    string `json:"id"`
	Token string `json:"token"`
}

func (h *Handler) EvalActors(w http.ResponseWriter, r *http.Request) {
	if !h.evalEnabled {
		WriteError(w, http.StatusNotFound, "EVAL_DISABLED", "eval endpoints are disabled", nil)
		return
	}

	var req evalActorsReq
	if err := DecodeJSON(r, &req); err != nil {
		WriteError(w, http.StatusBadRequest, "INVALID_JSON", "invalid request body", nil)
		return
	}
	if req.Riders < 0 || req.Restaurants < 0 || req.Customers < 0 || req.Riders > 500 || req.Restaurants > 200 || req.Customers > 500 {
		WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "actor counts out of range", nil)
		return
	}
	capacity := req.RiderCapacity
	if capacity <= 0 {
		capacity = 2
	}
	baseLat, baseLng := 28.6139, 77.2090
	if req.Near != nil {
		baseLat, baseLng = req.Near.Lat, req.Near.Lng
	}

	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}
	defer tx.Rollback(r.Context())

	ridersOut := make([]evalRiderOut, 0, req.Riders)
	restaurantsOut := make([]evalActorOut, 0, req.Restaurants)
	customersOut := make([]evalActorOut, 0, req.Customers)

	geoLocations := make([]*redis.GeoLocation, 0, req.Riders)
	zMembers := make([]redis.Z, 0, req.Riders)
	nowSec := float64(time.Now().Unix())

	for i := 0; i < req.Riders; i++ {
		id := "rdr_" + uuid.NewString()
		email := id + "@eval.tomato.live"
		lat, lng := jitterCoord(baseLat, baseLng, i)
		if _, err := tx.Exec(r.Context(),
			`INSERT INTO users (id, email, name, role, password_hash, default_lat, default_lng)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			id, email, fmt.Sprintf("Eval Rider %d", i+1), RoleRider, h.evalHash, lat, lng,
		); err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to insert rider user", nil)
			return
		}
		if _, err := tx.Exec(r.Context(),
			`INSERT INTO riders (user_id, capacity, load) VALUES ($1, $2, 0)`,
			id, capacity,
		); err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to insert rider", nil)
			return
		}
		tok, err := h.jwt.Sign(id, RoleRider, email)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "token error", nil)
			return
		}
		ridersOut = append(ridersOut, evalRiderOut{ID: id, Token: tok, Capacity: capacity})
		geoLocations = append(geoLocations, &redis.GeoLocation{Name: id, Longitude: lng, Latitude: lat})
		zMembers = append(zMembers, redis.Z{Score: nowSec, Member: id})
	}

	for i := 0; i < req.Restaurants; i++ {
		id := "rst_" + uuid.NewString()
		email := id + "@eval.tomato.live"
		lat, lng := jitterCoord(baseLat, baseLng, i+1000)
		if _, err := tx.Exec(r.Context(),
			`INSERT INTO users (id, email, name, role, password_hash, default_lat, default_lng)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			id, email, fmt.Sprintf("Eval Kitchen %d", i+1), RoleRestaurant, h.evalHash, lat, lng,
		); err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to insert restaurant user", nil)
			return
		}
		if _, err := tx.Exec(r.Context(),
			`INSERT INTO restaurants (id, name, lat, lng) VALUES ($1, $2, $3, $4)`,
			id, fmt.Sprintf("Eval Kitchen %d", i+1), lat, lng,
		); err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to insert restaurant", nil)
			return
		}
		if _, err := tx.Exec(r.Context(),
			`INSERT INTO menu_items (id, restaurant_id, name, price_paise, is_default)
			 VALUES ($1, $2, 'Eval Default Meal', 25000, true)`,
			"item_"+uuid.NewString(), id,
		); err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to insert menu item", nil)
			return
		}
		tok, err := h.jwt.Sign(id, RoleRestaurant, email)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "token error", nil)
			return
		}
		restaurantsOut = append(restaurantsOut, evalActorOut{ID: id, Token: tok})
	}

	for i := 0; i < req.Customers; i++ {
		id := "cst_" + uuid.NewString()
		email := id + "@eval.tomato.live"
		lat, lng := jitterCoord(baseLat, baseLng, i+2000)
		if _, err := tx.Exec(r.Context(),
			`INSERT INTO users (id, email, name, role, password_hash, default_lat, default_lng)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			id, email, fmt.Sprintf("Eval Customer %d", i+1), RoleCustomer, h.evalHash, lat, lng,
		); err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to insert customer", nil)
			return
		}
		tok, err := h.jwt.Sign(id, RoleCustomer, email)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "token error", nil)
			return
		}
		customersOut = append(customersOut, evalActorOut{ID: id, Token: tok})
	}

	if err := tx.Commit(r.Context()); err != nil {
		WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "commit failed", nil)
		return
	}

	// Seed eval riders into Redis GEO near the requested coordinate.
	if h.rdb != nil && len(geoLocations) > 0 {
		pipe := h.rdb.Pipeline()
		pipe.GeoAdd(r.Context(), RedisKeyRidersGeo, geoLocations...)
		pipe.ZAdd(r.Context(), RedisKeyRidersLastSeen, zMembers...)
		_, _ = pipe.Exec(r.Context())
	}

	WriteJSON(w, http.StatusOK, map[string]any{
		"riders":      ridersOut,
		"restaurants": restaurantsOut,
		"customers":   customersOut,
	})
}

func jitterCoord(baseLat, baseLng float64, idx int) (float64, float64) {
	angle := float64(idx) * 2.39996 // golden angle radians
	radius := 0.002 * math.Sqrt(float64((idx%25)+1))
	return baseLat + radius*math.Cos(angle), baseLng + radius*math.Sin(angle)
}

// SeedDemoUsers idempotently creates the 4 one-click test accounts on boot.
func SeedDemoUsers(ctx context.Context, pool *pgxpool.Pool) error {
	hashBytes, err := bcrypt.GenerateFromPassword([]byte("demo1234"), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	hash := string(hashBytes)

	demos := []struct {
		id, email, name, role string
		lat, lng              float64
	}{
		{"demo_customer_1", "customer@tomato.live", "Blocky Bob", RoleCustomer, 28.6180, 77.2140},
		{"demo_restaurant_1", "restaurant@tomato.live", "Brick Oven Pizza", RoleRestaurant, 28.6139, 77.2090},
		{"demo_rider_1", "rider@tomato.live", "Turbo Tim", RoleRider, 28.6150, 77.2100},
		{"demo_admin_1", "admin@tomato.live", "Town Ops", RoleAdmin, 28.6139, 77.2090},
	}

	for _, d := range demos {
		if _, err := pool.Exec(ctx,
			`INSERT INTO users (id, email, name, role, password_hash, default_lat, default_lng)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)
			 ON CONFLICT (email) DO NOTHING`,
			d.id, d.email, d.name, d.role, hash, d.lat, d.lng,
		); err != nil {
			return err
		}
	}

	if _, err := pool.Exec(ctx,
		`INSERT INTO restaurants (id, name, lat, lng, prep_time_sec)
		 VALUES ('demo_restaurant_1', 'Brick Oven Pizza', 28.6139, 77.2090, 600)
		 ON CONFLICT (id) DO NOTHING`,
	); err != nil {
		return err
	}

	items := []struct {
		id, name  string
		price     int64
		isDefault bool
	}{
		{"item_margherita", "Blocky Margherita", 24900, true},
		{"item_paneer", "Toy Town Paneer Melt", 32900, false},
		{"item_fries", "Pixel Peri-Peri Fries", 14900, false},
	}
	for _, it := range items {
		if _, err := pool.Exec(ctx,
			`INSERT INTO menu_items (id, restaurant_id, name, price_paise, is_default)
			 VALUES ($1, 'demo_restaurant_1', $2, $3, $4)
			 ON CONFLICT (id) DO NOTHING`,
			it.id, it.name, it.price, it.isDefault,
		); err != nil {
			return err
		}
	}

	_, err = pool.Exec(ctx,
		`INSERT INTO riders (user_id, capacity, load)
		 VALUES ('demo_rider_1', 2, 0)
		 ON CONFLICT (user_id) DO NOTHING`,
	)
	return err
}
