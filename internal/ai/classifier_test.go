package ai

import (
	"testing"

	"github.com/Saransh123344/tomato-live/internal/order"
)

func TestClassifyDelayStatus(t *testing.T) {
	if r, _ := ClassifyDelayStatus(order.StatusPlaced, false, false, 0, 600, 30); r != DelayPaymentPending {
		t.Fatalf("got %s, want PAYMENT_PENDING", r)
	}
	if r, _ := ClassifyDelayStatus(order.StatusAccepted, true, false, 0, 600, 750); r != DelayKitchenPrep {
		t.Fatalf("got %s, want KITCHEN_PREP_DELAY", r)
	}
	if r, _ := ClassifyDelayStatus(order.StatusReady, true, false, 2, 600, 90); r != DelayRiderAssignment {
		t.Fatalf("got %s, want RIDER_ASSIGNMENT_DELAY", r)
	}
	if r, _ := ClassifyDelayStatus(order.StatusPickedUp, true, true, 0, 600, 1500); r != DelayTransit {
		t.Fatalf("got %s, want TRANSIT_DELAY", r)
	}
	if r, _ := ClassifyDelayStatus(order.StatusDelivered, true, true, 0, 600, 2000); r != DelayOnTime {
		t.Fatalf("got %s, want ON_TIME", r)
	}
}
