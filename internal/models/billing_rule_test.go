package models

import (
	"testing"

	"github.com/shopspring/decimal"
)

// TestBilledHours pins the basis' billing rule: a job up to the minimum is billed
// at the minimum, a longer one rounds UP to the increment, exact multiples stay
// put, and a basis without a rule bills the typed hours unchanged.
func TestBilledHours(t *testing.T) {
	cases := []struct {
		name, increment, minimum, hours, want string
	}{
		{"no rule", "0", "0", "2.1", "2.1"},
		{"quarter rounds up", "0.25", "0", "2.1", "2.25"},
		{"exact multiple stays", "0.25", "0", "2.25", "2.25"},
		{"tenth no float drift", "0.1", "0", "1.1", "1.1"},
		{"half hour", "0.5", "0", "0.01", "0.5"},
		{"minimum floors", "0", "1", "0.4", "1"},
		{"minimum above rounding", "0.25", "1", "0.3", "1"},
		{"above minimum rounds", "0.25", "1", "1.05", "1.25"},
		{"short job at a minimum between two steps", "0.5", "0.75", "0.2", "0.75"},
		{"that booking billed again", "0.5", "0.75", "0.75", "0.75"},
		{"job between that step and the minimum", "0.5", "0.75", "0.6", "0.75"},
		{"longer job at that minimum", "0.5", "0.75", "0.8", "1"},
		{"short job at a minimum below the step", "1", "0.5", "0.4", "1"},
		{"job of that minimum", "1", "0.5", "0.5", "1"},
	}
	for _, c := range cases {
		b := PriceBase{BillingIncrementH: dec(c.increment), MinimumH: dec(c.minimum)}
		if got := b.BilledHours(dec(c.hours)); !got.Equal(dec(c.want)) {
			t.Errorf("%s: BilledHours(%s) = %s, want %s", c.name, c.hours, got, c.want)
		}
		if want := c.increment != "0" || c.minimum != "0"; b.HasBillingRule() != want {
			t.Errorf("%s: HasBillingRule = %v, want %v", c.name, b.HasBillingRule(), want)
		}
	}
}

// TestBilledHoursStay: a booking keeps only its billed hours, and a change, a
// copy and a recalculation bill them again. No rule may let them grow. Nor may a
// longer job cost less than a shorter one.
func TestBilledHoursStay(t *testing.T) {
	steps := []string{"0", "0.1", "0.25", "0.333", "0.5", "1", "1.5"}
	for _, increment := range steps {
		for _, minimum := range append(steps, "0.75", "0.4", "2.2") {
			b := PriceBase{BillingIncrementH: dec(increment), MinimumH: dec(minimum)}
			shorter := decimal.Zero
			for minutes := int64(1); minutes <= 240; minutes++ {
				measured := decimal.NewFromInt(minutes).DivRound(decimal.NewFromInt(60), 2)
				billed := b.BilledHours(measured)
				if again := b.BilledHours(billed); !again.Equal(billed) {
					t.Fatalf("increment %s, minimum %s: %s h are billed as %s h, and later as %s h", increment, minimum, measured, billed, again)
				}
				if billed.LessThan(measured) || billed.LessThan(b.MinimumH) || billed.LessThan(shorter) {
					t.Fatalf("increment %s, minimum %s: %s h are billed as %s h, less work as %s h", increment, minimum, measured, billed, shorter)
				}
				shorter = billed
			}
		}
	}
}
