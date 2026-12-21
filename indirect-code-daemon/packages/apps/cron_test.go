package apps

import (
	"testing"
	"time"
)

func TestCronSchedule(t *testing.T) {
	t.Parallel()

	t1 := time.Date(2026, time.March, 16, 9, 30, 0, 0, time.UTC) // Monday

	cases := []struct {
		expr  string
		at    time.Time
		match bool
	}{
		{"* * * * *", t1, true},
		{"*/15 * * * *", t1, true},
		{"*/15 * * * *", t1.Add(time.Minute), false},
		{"30 9 * * 1-5", t1, true},
		{"30 9 * * 6,0", t1, false},
		{"30 9 1,16,30 * *", t1, true},
		{"30 9 1-15 * *", t1, false},
		{"0-59/30 9-17 * MAR MON", t1, true},
		{"0 0 * * 7", time.Date(2026, time.March, 15, 0, 0, 0, 0, time.UTC), true}, // Sunday = 7
		// Vixie DOM + DOW union when both restricted: Monday March 16 matches DOW=1 even though DOM=1 doesn't.
		{"30 9 1 * 1", t1, true},
		{"30 9 16 * 5", t1, true},
		{"30 9 1 * 5", t1, false},
	}

	for _, tc := range cases {
		sched, err := ParseCron(tc.expr)
		if err != nil {
			t.Fatalf("ParseCron(%q) failed: %v", tc.expr, err)
		}
		if got := sched.Matches(tc.at); got != tc.match {
			t.Fatalf("ParseCron(%q).Matches(%v) = %v, want %v", tc.expr, tc.at, got, tc.match)
		}
	}

	// NextAfter verification.
	sched, err := ParseCron("45 9 * * 1-5")
	if err != nil {
		t.Fatal(err)
	}
	next, ok := sched.NextAfter(t1)
	if !ok {
		t.Fatalf("expected NextAfter to find a match")
	}
	wantNext := time.Date(2026, time.March, 16, 9, 45, 0, 0, time.UTC)
	if !next.Equal(wantNext) {
		t.Fatalf("NextAfter = %v, want %v", next, wantNext)
	}

	// Invalid expressions.
	for _, bad := range []string{
		"",
		"* * * *",
		"* * * * * *",
		"60 * * * *",
		"* 24 * * *",
		"* * 0 * *",
		"* * * 13 *",
		"* * * * 8",
		"*/0 * * * *",
		"10-5 * * * *",
		"foo * * * *",
	} {
		if _, err := ParseCron(bad); err == nil {
			t.Fatalf("expected ParseCron(%q) to fail", bad)
		}
	}
}
