package ratelimit

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Saransh123344/tomato-live/internal/auth"
)

var incrWithTTLScrip = redis.NewScript(`
local current = redis.call("INCR", KEYS[1])
if current == 1 then
	redis.call("PEXPIRE", KEYS[1], ARGV[1])
end
local ttl = redis.call("PTTL", KEYS[1])
return {current, ttl}
`)

type Limiter struct {
	rdb *redis.Client
}

func New(rdb *redis.Client) *Limiter {
	return &Limiter{rdb: rdb}
}

func (l *Limiter) PerIP(bucket string, limit int, window time.Duration) func(http.Handler) http.Handler {
	return l.middleware(bucket, limit, window, func(r *http.Request) string {
		return "ip:" + clientIP(r)
	})
}

func (l *Limiter) PerUser(bucket string, limit int, window time.Duration) func(http.Handler) http.Handler {
	return l.middleware(bucket, limit, window, func(r *http.Request) string {
		if claims, ok := auth.ClaimsFromContext(r.Context()); ok && claims.UserID != "" {
			return "usr:" + claims.UserID
		}
		return "ip:" + clientIP(r)
	})
}

func (l *Limiter) middleware(
	bucket string,
	limit int,
	window time.Duration,
	keyFn func(*http.Request) string,
) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if l == nil || l.rdb == nil || limit <= 0 {
				next.ServeHTTP(w, r)
				return
			}

			key := fmt.Sprintf("rl:%s:%s", bucket, keyFn(r))
			res, err := incrWithTTLScrip.Run(r.Context(), l.rdb, []string{key}, window.Milliseconds()).Int64Slice()
			if err != nil || len(res) < 2 {
				// Fail open if Redis is momentarily unreachable.
				next.ServeHTTP(w, r)
				return
			}

			count := int(res[0])
			ttlMs := res[1]
			if ttlMs < 0 {
				ttlMs = window.Milliseconds()
			}
			resetSec := (ttlMs + 999) / 1000
			remaining := limit - count
			if remaining < 0 {
				remaining = 0
			}

			w.Header().Set("X-RateLimit-Limit", strconv.Itoa(limit))
			w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetSec, 10))

			if count > limit {
				w.Header().Set("Retry-After", strconv.FormatInt(resetSec, 10))
				auth.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "too many requests; please retry shortly", map[string]any{
					"limit":               limit,
					"retry_after_seconds": resetSec,
				})
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func clientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if idx := strings.Index(xff, ","); idx > 0 {
			return strings.TrimSpace(xff[:idx])
		}
		return xff
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
