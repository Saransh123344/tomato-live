package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Saransh123344/tomato-live/internal/auth"
	"github.com/Saransh123344/tomato-live/internal/order"
	"github.com/Saransh123344/tomato-live/internal/realtime"
)

type DelayReason string

const (
	DelayOnTime          DelayReason = "ON_TIME"
	DelayPaymentPending  DelayReason = "PAYMENT_PENDING"
	DelayKitchenPrep     DelayReason = "KITCHEN_PREP_DELAY"
	DelayRiderAssignment DelayReason = "RIDER_ASSIGNMENT_DELAY"
	DelayPickup          DelayReason = "PICKUP_DELAY"
	DelayTransit         DelayReason = "TRANSIT_DELAY"
)

type DelayClassification struct {
	OrderID    string      `json:"order_id"`
	Status     string      `json:"status"`
	Reason     DelayReason `json:"reason"`
	Detail     string      `json:"detail"`
	ElapsedSec int         `json:"elapsed_sec"`
}

// ClassifyDelayStatus deterministically classifies why an order is delayed.
func ClassifyDelayStatus(status string, paid bool, riderAssigned bool, expiredOffers int, prepSec int, stageElapsedSec int) (DelayReason, string) {
	switch status {
	case order.StatusDelivered, order.StatusCancelled:
		return DelayOnTime, fmt.Sprintf("Order is %s.", status)
	case order.StatusPlaced:
		if !paid {
			return DelayPaymentPending, "Waiting for payment confirmation before the restaurant can accept."
		}
		if stageElapsedSec > 180 {
			return DelayKitchenPrep, fmt.Sprintf("Restaurant has not accepted yet (%ds since placed).", stageElapsedSec)
		}
		return DelayOnTime, "Order placed and awaiting restaurant acceptance."
	case order.StatusAccepted:
		if stageElapsedSec > prepSec {
			return DelayKitchenPrep, fmt.Sprintf("Kitchen prep exceeded estimate (%ds vs %ds).", stageElapsedSec, prepSec)
		}
		return DelayOnTime, "Restaurant is preparing your order."
	case order.StatusReady:
		if !riderAssigned {
			if expiredOffers > 0 || stageElapsedSec > 60 {
				return DelayRiderAssignment, fmt.Sprintf("Finding a nearby rider (%d expired offers, waiting %ds).", expiredOffers, stageElapsedSec)
			}
			return DelayOnTime, "Order is ready; assigning the nearest rider now."
		}
		if stageElapsedSec > 300 {
			return DelayPickup, fmt.Sprintf("Rider assigned but pickup is taking longer than expected (%ds).", stageElapsedSec)
		}
		return DelayOnTime, "Rider is heading to the restaurant for pickup."
	case order.StatusPickedUp:
		if stageElapsedSec > 1200 {
			return DelayTransit, fmt.Sprintf("Order has been in transit for %ds.", stageElapsedSec)
		}
		return DelayOnTime, "Rider has picked up your order and is on the way."
	default:
		return DelayOnTime, "Order is progressing normally."
	}
}

type Service struct {
	pool    *pgxpool.Pool
	hub     *realtime.Hub
	baseURL string
	apiKey  string
	model   string
	client  *http.Client
}

func NewService(pool *pgxpool.Pool, hub *realtime.Hub, baseURL, apiKey, model string) *Service {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = "https://models.github.ai/inference"
	}
	if strings.TrimSpace(model) == "" {
		model = "openai/gpt-4o-mini"
	}
	return &Service{
		pool:    pool,
		hub:     hub,
		baseURL: baseURL,
		apiKey:  strings.TrimSpace(apiKey),
		model:   strings.TrimSpace(model),
		client:  &http.Client{Timeout: 15 * time.Second},
	}
}

type askReq struct {
	OrderID  string `json:"order_id"`
	Question string `json:"question"`
}

func (s *Service) AskSupport(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.ClaimsFromContext(r.Context())
	var req askReq
	if err := auth.DecodeJSON(r, &req); err != nil {
		auth.WriteError(w, http.StatusBadRequest, "INVALID_JSON", "invalid request body", nil)
		return
	}
	req.Question = strings.TrimSpace(req.Question)
	if req.Question == "" {
		auth.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "question is required", nil)
		return
	}

	orderID := strings.TrimSpace(req.OrderID)
	if orderID == "" {
		err := s.pool.QueryRow(r.Context(),
			`SELECT id FROM orders WHERE customer_id = $1 ORDER BY created_at DESC LIMIT 1`,
			claims.UserID,
		).Scan(&orderID)
		if err != nil {
			auth.WriteError(w, http.StatusNotFound, "ORDER_NOT_FOUND", "no order found for user", nil)
			return
		}
	}

	// Enforce ownership strictly before invoking any tool or LLM.
	orderData, code, msg := s.toolGetOrder(r.Context(), claims, orderID)
	if code != "" {
		status := http.StatusForbidden
		if code == "ORDER_NOT_FOUND" {
			status = http.StatusNotFound
		}
		auth.WriteError(w, status, code, msg, nil)
		return
	}

	timelineData := s.toolGetTimeline(r.Context(), orderID)
	etaData := s.toolGetETA(r.Context(), orderID)
	delay := s.classifyOrder(r.Context(), orderID)

	toolsUsed := []string{"get_order", "get_order_timeline", "get_eta"}
	answer := ""
	source := "fallback"

	if s.apiKey != "" {
		llmAns, used, err := s.askLLMWithTools(r.Context(), claims, orderID, req.Question)
		if err != nil {
			slog.Warn("llm support fallback", "order_id", orderID, "model", s.model, "err", err)
		} else if llmAns != "" {
			answer = llmAns
			source = "llm"
			if len(used) > 0 {
				toolsUsed = used
			}
		}
	}

	if answer == "" {
		answer = buildGroundedFallback(req.Question, orderData, etaData, delay)
	}

	auth.WriteJSON(w, http.StatusOK, map[string]any{
		"order_id":     orderID,
		"status":       orderData["status"],
		"eta_seconds":  etaData["eta_seconds"],
		"delay_reason": delay.Reason,
		"delay_detail": delay.Detail,
		"answer":       answer,
		"source":       source,
		"tools_used":   toolsUsed,
		"timeline":     timelineData,
	})
}

// OpsDelays handles GET /api/ops/delays (admin/ops view of active order delay classifications).
func (s *Service) OpsDelays(w http.ResponseWriter, r *http.Request) {
	rows, err := s.pool.Query(r.Context(),
		`SELECT id FROM orders WHERE status NOT IN ('DELIVERED', 'CANCELLED') ORDER BY created_at DESC LIMIT 100`,
	)
	if err != nil {
		auth.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "db error", nil)
		return
	}
	defer rows.Close()

	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}

	delays := make([]DelayClassification, 0, len(ids))
	counts := make(map[DelayReason]int)
	for _, id := range ids {
		c := s.classifyOrder(r.Context(), id)
		delays = append(delays, c)
		counts[c.Reason]++
	}

	auth.WriteJSON(w, http.StatusOK, map[string]any{
		"summary": counts,
		"orders":  delays,
	})
}

func (s *Service) toolGetOrder(ctx context.Context, claims *auth.Claims, orderID string) (map[string]any, string, string) {
	var (
		custID, restID, status string
		riderID                *string
		total                  int64
		paidAt                 *time.Time
		createdAt, updatedAt   time.Time
	)
	err := s.pool.QueryRow(ctx,
		`SELECT customer_id, restaurant_id, rider_id, status, total_paise, paid_at, created_at, updated_at
		 FROM orders WHERE id = $1`,
		orderID,
	).Scan(&custID, &restID, &riderID, &status, &total, &paidAt, &createdAt, &updatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "ORDER_NOT_FOUND", "order not found"
		}
		return nil, "INTERNAL_ERROR", "db error"
	}

	allowed := claims.Role == auth.RoleAdmin ||
		custID == claims.UserID ||
		restID == claims.UserID ||
		(riderID != nil && *riderID == claims.UserID)
	if !allowed {
		return nil, "FORBIDDEN", "not allowed to access this order"
	}

	return map[string]any{
		"order_id":      orderID,
		"status":        status,
		"total":         total,
		"paid":          paidAt != nil,
		"rider_id":      riderID,
		"restaurant_id": restID,
		"created_at":    createdAt.UTC().Format(time.RFC3339),
		"updated_at":    updatedAt.UTC().Format(time.RFC3339),
	}, "", ""
}

func (s *Service) toolGetTimeline(ctx context.Context, orderID string) []map[string]any {
	rows, err := s.pool.Query(ctx,
		`SELECT from_status, to_status, actor_role, created_at
		 FROM order_events WHERE order_id = $1 ORDER BY id ASC`,
		orderID,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()

	out := make([]map[string]any, 0)
	for rows.Next() {
		var from, role *string
		var to string
		var ts time.Time
		if err := rows.Scan(&from, &to, &role, &ts); err == nil {
			out = append(out, map[string]any{
				"from": from,
				"to":   to,
				"role": role,
				"at":   ts.UTC().Format(time.RFC3339),
			})
		}
	}
	return out
}

func (s *Service) toolGetETA(ctx context.Context, orderID string) map[string]any {
	if s.hub == nil {
		return map[string]any{"eta_seconds": 0}
	}
	snap, err := s.hub.Snapshot(ctx, orderID, "eta")
	if err != nil {
		return map[string]any{"eta_seconds": 0}
	}
	return map[string]any{
		"status":      snap.Status,
		"eta_seconds": snap.ETASeconds,
		"rider_lat":   snap.RiderLat,
		"rider_lng":   snap.RiderLng,
	}
}

func (s *Service) classifyOrder(ctx context.Context, orderID string) DelayClassification {
	var (
		status    string
		paidAt    *time.Time
		riderID   *string
		updatedAt time.Time
		prepSec   int
	)
	err := s.pool.QueryRow(ctx,
		`SELECT o.status, o.paid_at, o.rider_id, o.updated_at, r.prep_time_sec
		 FROM orders o JOIN restaurants r ON r.id = o.restaurant_id
		 WHERE o.id = $1`,
		orderID,
	).Scan(&status, &paidAt, &riderID, &updatedAt, &prepSec)
	if err != nil {
		return DelayClassification{OrderID: orderID, Reason: DelayOnTime}
	}

	var expiredOffers int
	_ = s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM offers WHERE order_id = $1 AND status = 'EXPIRED'`,
		orderID,
	).Scan(&expiredOffers)

	elapsed := int(time.Since(updatedAt).Seconds())
	if elapsed < 0 {
		elapsed = 0
	}
	reason, detail := ClassifyDelayStatus(status, paidAt != nil, riderID != nil, expiredOffers, prepSec, elapsed)
	return DelayClassification{
		OrderID:    orderID,
		Status:     status,
		Reason:     reason,
		Detail:     detail,
		ElapsedSec: elapsed,
	}
}

func buildGroundedFallback(question string, orderData, etaData map[string]any, delay DelayClassification) string {
	status, _ := orderData["status"].(string)
	etaSec, _ := etaData["eta_seconds"].(int)
	etaMin := (etaSec + 59) / 60

	if status == order.StatusDelivered {
		return fmt.Sprintf("Your order %s has already been DELIVERED.", delay.OrderID)
	}
	if status == order.StatusCancelled {
		return fmt.Sprintf("Your order %s was CANCELLED.", delay.OrderID)
	}

	qLower := strings.ToLower(question)
	if strings.Contains(qLower, "late") || strings.Contains(qLower, "delay") || strings.Contains(qLower, "why") {
		return fmt.Sprintf("Order %s is currently %s (ETA ~%d min). Status note [%s]: %s",
			delay.OrderID, status, etaMin, delay.Reason, delay.Detail)
	}
	return fmt.Sprintf("Order %s is currently %s with an estimated delivery time of about %d min (%s).",
		delay.OrderID, status, etaMin, delay.Detail)
}

// askLLMWithTools runs an OpenAI-compatible function-calling loop (works with GitHub Models, OpenRouter, Groq).
func (s *Service) askLLMWithTools(ctx context.Context, claims *auth.Claims, orderID, question string) (string, []string, error) {
	url := s.baseURL + "/chat/completions"

	toolsSpec := []map[string]any{
		{
			"type": "function",
			"function": map[string]any{
				"name":        "get_order",
				"description": "Fetch the real-time status, payment state, and rider assignment for the user's order.",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"order_id": map[string]any{"type": "string"}},
					"required":   []string{"order_id"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "get_order_timeline",
				"description": "Fetch the chronological status transition events for the order.",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"order_id": map[string]any{"type": "string"}},
					"required":   []string{"order_id"},
				},
			},
		},
		{
			"type": "function",
			"function": map[string]any{
				"name":        "get_eta",
				"description": "Fetch the live ETA in seconds and rider coordinates for the order.",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"order_id": map[string]any{"type": "string"}},
					"required":   []string{"order_id"},
				},
			},
		},
	}

	messages := []any{
		map[string]any{
			"role":    "system",
			"content": "You are Tomato Live support. Always call get_order, get_eta, and/or get_order_timeline before answering. Never invent a status, ETA, or rider location. Keep answers concise (1-3 sentences) and include the exact order status (e.g. PICKED_UP).",
		},
		map[string]any{
			"role":    "user",
			"content": fmt.Sprintf("Order ID: %s\nCustomer question: %s", orderID, question),
		},
	}

	used := make([]string, 0, 3)

	for step := 0; step < 3; step++ {
		payload := map[string]any{
			"model":    s.model,
			"messages": messages,
			"tools":    toolsSpec,
		}
		body, _ := json.Marshal(payload)

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if err != nil {
			return "", used, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+s.apiKey)

		resp, err := s.client.Do(req)
		if err != nil {
			return "", used, err
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", used, fmt.Errorf("llm status %d: %s", resp.StatusCode, string(raw))
		}

		var parsed struct {
			Choices []struct {
				Message struct {
					Role      string `json:"role"`
					Content   string `json:"content"`
					ToolCalls []struct {
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Choices) == 0 {
			return "", used, errors.New("empty llm response")
		}

		msg := parsed.Choices[0].Message
		if len(msg.ToolCalls) == 0 {
			return strings.TrimSpace(msg.Content), used, nil
		}

		messages = append(messages, msg)

		for _, tc := range msg.ToolCalls {
			used = append(used, tc.Function.Name)

			// Pin strictly to the verified orderID so the model cannot pivot to another order.
			var result any
			switch tc.Function.Name {
			case "get_order":
				data, _, _ := s.toolGetOrder(ctx, claims, orderID)
				result = data
			case "get_order_timeline":
				result = map[string]any{"events": s.toolGetTimeline(ctx, orderID)}
			case "get_eta":
				result = s.toolGetETA(ctx, orderID)
			default:
				result = map[string]any{"error": "unknown tool"}
			}
			resBytes, _ := json.Marshal(result)
			messages = append(messages, map[string]any{
				"role":         "tool",
				"tool_call_id": tc.ID,
				"content":      string(resBytes),
			})
		}
	}

	// Final synthesis turn without tools so free-tier models cannot loop forever on tool calls.
	messages = append(messages, map[string]any{
		"role":    "user",
		"content": "Using only the tool results already gathered above, provide a concise, grounded final answer now.",
	})
	finalBody, _ := json.Marshal(map[string]any{
		"model":    s.model,
		"messages": messages,
	})
	if finalReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(finalBody)); err == nil {
		finalReq.Header.Set("Content-Type", "application/json")
		finalReq.Header.Set("Authorization", "Bearer "+s.apiKey)
		if finalResp, err := s.client.Do(finalReq); err == nil {
			raw, _ := io.ReadAll(io.LimitReader(finalResp.Body, 1<<20))
			finalResp.Body.Close()
			if finalResp.StatusCode == http.StatusOK {
				var parsed struct {
					Choices []struct {
						Message struct {
							Content string `json:"content"`
						} `json:"message"`
					} `json:"choices"`
				}
				if err := json.Unmarshal(raw, &parsed); err == nil && len(parsed.Choices) > 0 {
					if ans := strings.TrimSpace(parsed.Choices[0].Message.Content); ans != "" {
						return ans, used, nil
					}
				}
			}
		}
	}

	return "", used, errors.New("max tool turns reached")

}
