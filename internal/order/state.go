package order

import (
	"fmt"

	"github.com/Saransh123344/tomato-live/internal/auth"
)

const (
	StatusPlaced    = "PLACED"
	StatusAccepted  = "ACCEPTED"
	StatusReady     = "READY"
	StatusPickedUp  = "PICKED_UP"
	StatusDelivered = "DELIVERED"
	StatusCancelled = "CANCELLED"
)

type TransitionError struct {
	Code    string
	Message string
	From    string
	To      string
}

func (e *TransitionError) Error() string { return e.Message }

// ValidateTransition enforces the legal order state machine, role ownership, and payment gate.
func ValidateTransition(from, to, role string, paid bool, isOwnerCustomer, isOwnerRestaurant, isAssignedRider bool) *TransitionError {
	if from == to {
		return &TransitionError{
			Code:    "INVALID_TRANSITION",
			Message: fmt.Sprintf("order is already in status %s", from),
			From:    from,
			To:      to,
		}
	}

	isAdmin := role == auth.RoleAdmin

	switch to {
	case StatusAccepted:
		if from != StatusPlaced {
			return &TransitionError{Code: "INVALID_TRANSITION", Message: "can only accept a PLACED order", From: from, To: to}
		}
		if !isAdmin && !(role == auth.RoleRestaurant && isOwnerRestaurant) {
			return &TransitionError{Code: "FORBIDDEN", Message: "only the owning restaurant can accept this order", From: from, To: to}
		}
		if !paid {
			return &TransitionError{Code: "PAYMENT_REQUIRED", Message: "order must be paid before it can be accepted", From: from, To: to}
		}
		return nil

	case StatusReady:
		if from != StatusAccepted {
			return &TransitionError{Code: "INVALID_TRANSITION", Message: "can only mark an ACCEPTED order as READY", From: from, To: to}
		}
		if !isAdmin && !(role == auth.RoleRestaurant && isOwnerRestaurant) {
			return &TransitionError{Code: "FORBIDDEN", Message: "only the owning restaurant can mark this order READY", From: from, To: to}
		}
		return nil

	case StatusPickedUp:
		if from != StatusReady {
			return &TransitionError{Code: "INVALID_TRANSITION", Message: "can only pick up a READY order", From: from, To: to}
		}
		if !isAdmin && !(role == auth.RoleRider && isAssignedRider) {
			return &TransitionError{Code: "FORBIDDEN", Message: "only the assigned rider can mark this order PICKED_UP", From: from, To: to}
		}
		return nil

	case StatusDelivered:
		if from != StatusPickedUp {
			return &TransitionError{Code: "INVALID_TRANSITION", Message: "can only deliver a PICKED_UP order", From: from, To: to}
		}
		if !isAdmin && !(role == auth.RoleRider && isAssignedRider) {
			return &TransitionError{Code: "FORBIDDEN", Message: "only the assigned rider can mark this order DELIVERED", From: from, To: to}
		}
		return nil

	case StatusCancelled:
		switch from {
		case StatusPlaced, StatusAccepted:
			if isAdmin || (role == auth.RoleCustomer && isOwnerCustomer) || (role == auth.RoleRestaurant && isOwnerRestaurant) {
				return nil
			}
			return &TransitionError{Code: "FORBIDDEN", Message: "not permitted to cancel this order", From: from, To: to}
		case StatusReady:
			if isAdmin || (role == auth.RoleRestaurant && isOwnerRestaurant) {
				return nil
			}
			return &TransitionError{Code: "FORBIDDEN", Message: "only restaurant or admin can cancel a READY order", From: from, To: to}
		default:
			return &TransitionError{Code: "INVALID_TRANSITION", Message: fmt.Sprintf("cannot cancel order in status %s", from), From: from, To: to}
		}

	default:
		return &TransitionError{Code: "INVALID_TRANSITION", Message: fmt.Sprintf("unknown target status %s", to), From: from, To: to}
	}
}
