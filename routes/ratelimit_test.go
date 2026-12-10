package routes

import (
	"testing"
	"time"
)

func TestWindowLimiterBoundDoesNotResetActiveKeys(t *testing.T) {
	l := &windowLimiter{max: 1, window: time.Minute, bound: 2}
	now := time.Now()
	if !l.allow("victim", now) {
		t.Fatal("first allow failed")
	}
	if l.allow("victim", now) {
		t.Fatal("victim should be rate limited")
	}
	// Flood unique keys past bound.
	_ = l.allow("k1", now)
	_ = l.allow("k2", now)
	_ = l.allow("k3", now)
	if l.allow("victim", now) {
		t.Fatal("flood reset victim's active lockout")
	}
	if !l.allow("victim", now.Add(2*time.Minute)) {
		t.Fatal("victim should be allowed after window expires")
	}
}
