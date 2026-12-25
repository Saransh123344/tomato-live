package order

import (
	"testing"

	"github.com/Saransh123344/tomato-live/internal/auth"
)

func TestStateMachineTransitions(t *testing.T) {
	// Unpaid accept rejected
	if err := ValidateTransition(StatusPlaced, StatusAccepted, auth.RoleRestaurant, false, false, true, false); err == nil || err.Code != "PAYMENT_REQUIRED" {
		t.Fatalf("expected PAYMENT_REQUIRED, got %v", err)
	}
	// Paid accept by owning restaurant succeeds
	if err := ValidateTransition(StatusPlaced, StatusAccepted, auth.RoleRestaurant, true, false, true, false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Skipping ACCEPTED -> DELIVERED rejected
	if err := ValidateTransition(StatusAccepted, StatusDelivered, auth.RoleRider, true, false, false, true); err == nil || err.Code != "INVALID_TRANSITION" {
		t.Fatalf("expected INVALID_TRANSITION, got %v", err)
	}
	// Customer cannot mark READY
	if err := ValidateTransition(StatusAccepted, StatusReady, auth.RoleCustomer, true, true, false, false); err == nil || err.Code != "FORBIDDEN" {
		t.Fatalf("expected FORBIDDEN, got %v", err)
	}
	// Cannot cancel after PICKED_UP
	if err := ValidateTransition(StatusPickedUp, StatusCancelled, auth.RoleCustomer, true, true, false, false); err == nil || err.Code != "INVALID_TRANSITION" {
		t.Fatalf("expected INVALID_TRANSITION, got %v", err)
	}
	// Assigned rider can PICKED_UP -> DELIVERED
	if err := ValidateTransition(StatusPickedUp, StatusDelivered, auth.RoleRider, true, false, false, true); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
