package realtime

import (
	"testing"

	"github.com/Saransh123344/tomato-live/internal/order"
)

func TestComputeETASeconds(t *testing.T) {
	if got := ComputeETASeconds(order.StatusDelivered, 600, 28.61, 77.20, 28.62, 77.21, nil, nil); got != 0 {
		t.Fatalf("delivered ETA = %d, want 0", got)
	}

	farLat, farLng := 28.60, 77.19
	nearLat, nearLng := 28.619, 77.209
	dropLat, dropLng := 28.62, 77.21

	etaFar := ComputeETASeconds(order.StatusPickedUp, 600, 28.61, 77.20, dropLat, dropLng, &farLat, &farLng)
	etaNear := ComputeETASeconds(order.StatusPickedUp, 600, 28.61, 77.20, dropLat, dropLng, &nearLat, &nearLng)

	if etaFar <= etaNear {
		t.Fatalf("expected closer rider to have smaller ETA: far=%d near=%d", etaFar, etaNear)
	}
}
