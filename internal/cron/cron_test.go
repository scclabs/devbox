/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cron

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

const testShanghaiTZ = "Asia/Shanghai"

func TestLoadLocation(t *testing.T) {
	t.Parallel()

	if loc, err := LoadLocation(""); err != nil || loc != time.UTC {
		t.Fatalf("LoadLocation(\"\") = (%v, %v), want (UTC, nil)", loc, err)
	}
	if loc, err := LoadLocation("   "); err != nil || loc != time.UTC {
		t.Fatalf("LoadLocation(spaces) = (%v, %v), want (UTC, nil)", loc, err)
	}
	if loc, err := LoadLocation("UTC"); err != nil || loc != time.UTC {
		t.Fatalf("LoadLocation(\"UTC\") = (%v, %v), want (UTC, nil)", loc, err)
	}
	for _, localTZ := range []string{"Local", "local", "LOCAL", " LoCaL "} {
		if _, err := LoadLocation(localTZ); err == nil {
			t.Fatalf("LoadLocation(%q) succeeded, want error", localTZ)
		}
	}
	if _, err := LoadLocation("Mars/Olympus"); err == nil {
		t.Fatal("LoadLocation(\"Mars/Olympus\") succeeded, want error")
	}

	loc1, err := LoadLocation(testShanghaiTZ)
	if err != nil {
		t.Fatalf("LoadLocation(%q) error = %v", testShanghaiTZ, err)
	}
	loc2, err := LoadLocation(" " + testShanghaiTZ + " ")
	if err != nil {
		t.Fatalf("LoadLocation(padded %q) error = %v", testShanghaiTZ, err)
	}
	if loc1 != loc2 {
		t.Fatalf("expected cached *time.Location pointer to be reused across calls")
	}
}

func TestParseValidateMatchesNextPrev(t *testing.T) {
	t.Parallel()

	shanghai, err := LoadLocation(testShanghaiTZ)
	if err != nil {
		t.Fatalf("LoadLocation(%s) error = %v", testShanghaiTZ, err)
	}

	// Weekday 09:00 Asia/Shanghai: Friday 2026-07-10 09:00 -> next is Monday 2026-07-13 09:00.
	const weekday9 = "0 9 * * MON-FRI"
	if err := Validate(weekday9); err != nil {
		t.Fatalf("Validate(%q) error = %v", weekday9, err)
	}
	sched, err := Parse(weekday9)
	if err != nil {
		t.Fatalf("Parse(%q) error = %v", weekday9, err)
	}
	sched2, err := Parse("  " + weekday9 + "  ")
	if err != nil || sched2 != sched {
		t.Fatalf("expected cached *Schedule pointer reuse, got err=%v same=%v", err, sched2 == sched)
	}

	friAt9 := time.Date(2026, 7, 10, 9, 0, 0, 0, shanghai)
	if !sched.Matches(friAt9) {
		t.Fatalf("Matches(%v) = false, want true", friAt9)
	}
	if sched.Matches(time.Date(2026, 7, 11, 9, 0, 0, 0, shanghai)) {
		t.Fatal("Matches(Saturday 09:00) = true, want false")
	}
	if sched.Matches(time.Date(2026, 7, 10, 9, 1, 0, 0, shanghai)) {
		t.Fatal("Matches(Friday 09:01) = true, want false")
	}

	next, ok := sched.Next(friAt9)
	wantNext := time.Date(2026, 7, 13, 9, 0, 0, 0, shanghai)
	if !ok || !next.Equal(wantNext) || next.Location() != shanghai {
		t.Fatalf("Next(Fri 09:00) = (%v, %v), want (%v, true)", next, ok, wantNext)
	}

	prev, ok := sched.Prev(time.Date(2026, 7, 12, 15, 0, 0, 0, shanghai))
	if !ok || !prev.Equal(friAt9) || prev.Location() != shanghai {
		t.Fatalf("Prev(Sun 15:00) = (%v, %v), want (%v, true)", prev, ok, friAt9)
	}

	// Exact match at boundary: Prev includes atOrBefore, Next is strictly after.
	prevExact, ok := sched.Prev(friAt9)
	if !ok || !prevExact.Equal(friAt9) {
		t.Fatalf("Prev(exact Fri 09:00) = (%v, %v), want (%v, true)", prevExact, ok, friAt9)
	}
	prevWithSecs, ok := sched.Prev(friAt9.Add(45 * time.Second))
	if !ok || !prevWithSecs.Equal(friAt9) {
		t.Fatalf("Prev(Fri 09:00:45) = (%v, %v), want (%v, true)", prevWithSecs, ok, friAt9)
	}

	// PrevBetween respects lower bound.
	if got, ok := sched.PrevBetween(friAt9.Add(time.Minute), time.Date(2026, 7, 12, 15, 0, 0, 0, shanghai)); ok {
		t.Fatalf("PrevBetween(after Fri 09:00, Sun 15:00) = (%v, true), want false", got)
	}
	if got, ok := sched.PrevBetween(friAt9, time.Date(2026, 7, 12, 15, 0, 0, 0, shanghai)); !ok || !got.Equal(friAt9) {
		t.Fatalf("PrevBetween(Fri 09:00, Sun 15:00) = (%v, %v), want (%v, true)", got, ok, friAt9)
	}
	if got, ok := sched.PrevBetween(friAt9.Add(30*time.Second), friAt9.Add(5*time.Minute)); ok {
		t.Fatalf("PrevBetween(Fri 09:00:30, Fri 09:05) = (%v, true), want false", got)
	}
	if _, ok := sched.PrevBetween(friAt9.Add(time.Hour), friAt9); ok {
		t.Fatal("PrevBetween with earliest > atOrBefore unexpectedly matched")
	}
}

func TestVixieSemanticsAndCalendarEdgeCases(t *testing.T) {
	t.Parallel()

	// Sunday as 7 (range 5-7 = Fri, Sat, Sun), step from value (15/30), and month names.
	weekend, err := Parse("15/30 8-12/2 * JUL 5-7")
	if err != nil {
		t.Fatalf("Parse(weekend) error = %v", err)
	}
	gotNext, ok := weekend.Next(time.Date(2026, 7, 12, 8, 14, 0, 0, time.UTC))
	wantSun := time.Date(2026, 7, 12, 8, 15, 0, 0, time.UTC)
	if !ok || !gotNext.Equal(wantSun) {
		t.Fatalf("Sunday 7 match Next() = (%v, %v), want (%v, true)", gotNext, ok, wantSun)
	}
	gotNext, ok = weekend.Next(wantSun)
	wantSun45 := time.Date(2026, 7, 12, 8, 45, 0, 0, time.UTC)
	if !ok || !gotNext.Equal(wantSun45) {
		t.Fatalf("step 15/30 Next() = (%v, %v), want (%v, true)", gotNext, ok, wantSun45)
	}

	// Sunday as 7 with step ("7/2" -> Sunday=0, Tue=2, Thu=4, Sat=6).
	sunStep, err := Parse("0 0 * * 7/2")
	if err != nil {
		t.Fatalf("Parse(7/2) error = %v", err)
	}
	if !sunStep.Matches(time.Date(2026, 7, 12, 0, 0, 0, 0, time.UTC)) { // Sunday
		t.Fatal("7/2 did not match Sunday")
	}
	if sunStep.Matches(time.Date(2026, 7, 13, 0, 0, 0, 0, time.UTC)) { // Monday
		t.Fatal("7/2 matched Monday")
	}
	if !sunStep.Matches(time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC)) { // Tuesday
		t.Fatal("7/2 did not match Tuesday")
	}

	// Standard Vixie OR semantics when BOTH dom and dow are restricted:
	// 15th of month OR Monday at 10:00.
	domOrDow, err := Parse("0 10 15 * MON")
	if err != nil {
		t.Fatalf("Parse(domOrDow) error = %v", err)
	}
	t1, ok := domOrDow.Next(time.Date(2026, 7, 12, 0, 0, 0, 0, time.UTC))
	if !ok || !t1.Equal(time.Date(2026, 7, 13, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("domOrDow first = (%v, %v), want Mon 2026-07-13 10:00", t1, ok)
	}
	t2, ok := domOrDow.Next(t1)
	if !ok || !t2.Equal(time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("domOrDow second = (%v, %v), want Wed 2026-07-15 10:00", t2, ok)
	}

	// Leap year Feb 29.
	leap, err := Parse("0 9 29 2 *")
	if err != nil {
		t.Fatalf("Parse(leap) error = %v", err)
	}
	leapNext, ok := leap.Next(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	if !ok || !leapNext.Equal(time.Date(2028, 2, 29, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("leap Next() = (%v, %v), want 2028-02-29 09:00 UTC", leapNext, ok)
	}
	leapPrev, ok := leap.Prev(time.Date(2028, 3, 1, 0, 0, 0, 0, time.UTC))
	if !ok || !leapPrev.Equal(time.Date(2028, 2, 29, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("leap Prev() = (%v, %v), want 2028-02-29 09:00 UTC", leapPrev, ok)
	}

	// Impossible date Feb 31 terminates cleanly with false.
	impossible, err := Parse("0 0 31 2 *")
	if err != nil {
		t.Fatalf("Parse(impossible) error = %v", err)
	}
	if _, ok := impossible.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); ok {
		t.Fatal("impossible date Feb 31 unexpectedly matched Next")
	}
	if _, ok := impossible.Prev(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); ok {
		t.Fatal("impossible date Feb 31 unexpectedly matched Prev")
	}

	// Nil receiver safety.
	var nilSched *Schedule
	refTime := time.Date(2026, 7, 10, 9, 0, 0, 0, time.UTC)
	if nilSched.Matches(refTime) {
		t.Fatal("nil Schedule.Matches returned true")
	}
	if _, ok := nilSched.Next(refTime); ok {
		t.Fatal("nil Schedule.Next returned true")
	}
	if _, ok := nilSched.Prev(refTime); ok {
		t.Fatal("nil Schedule.Prev returned true")
	}
}

func TestInvalidCronExpressions(t *testing.T) {
	t.Parallel()

	badExprs := []string{
		"",
		"* * *",
		"0 9 * *",
		"0 9 * * * *",
		"60 * * * *",
		"-1 * * * *",
		"* 24 * * *",
		"* * 0 * *",
		"* * 32 * *",
		"* * * 0 *",
		"* * * 13 *",
		"* * * * 8",
		"*/0 * * * *",
		"*/-1 * * * *",
		"*/ * * * *",
		"*/2/2 * * * *",
		"5-2 * * * *",
		"1-2-3 * * * *",
		"1,,2 * * * *",
		",1 * * * *",
		"1, * * * *",
		"* * * FOO *",
		"* * * * BAR",
		"0 9 * * 5-2",
	}
	for _, expr := range badExprs {
		if err := Validate(expr); err == nil {
			t.Errorf("Validate(%q) = nil, want error", expr)
		}
		if _, err := Parse(expr); err == nil {
			t.Errorf("Parse(%q) = nil, want error", expr)
		}
	}
}

func TestDSTTransitions(t *testing.T) {
	t.Parallel()

	ny, err := LoadLocation("America/New_York")
	if err != nil {
		t.Skipf("America/New_York tzdata unavailable: %v", err)
	}
	// Hourly at :30 across fall-back DST (2026-11-01 01:30 EDT -> 01:30 EST -> 02:30 EST).
	hourly, err := Parse("30 * * * *")
	if err != nil {
		t.Fatal(err)
	}
	beforeFallback := time.Date(2026, 11, 1, 0, 30, 0, 0, ny) // 00:30 EDT
	firstOne30, ok := hourly.Next(beforeFallback)
	if !ok || firstOne30.Sub(beforeFallback) != time.Hour {
		t.Fatalf("first 01:30 = (%v, %v), delta=%v", firstOne30, ok, firstOne30.Sub(beforeFallback))
	}
	secondOne30, ok := hourly.Next(firstOne30)
	if !ok || secondOne30.Sub(firstOne30) != time.Hour {
		t.Fatalf("second 01:30 (DST fall-back) = (%v, %v), delta=%v", secondOne30, ok, secondOne30.Sub(firstOne30))
	}
	// Prev from 02:45 EST should return 02:30 EST, then 01:30 EST.
	p1, ok := hourly.Prev(time.Date(2026, 11, 1, 2, 45, 0, 0, ny))
	if !ok || !p1.Equal(secondOne30.Add(time.Hour)) {
		t.Fatalf("Prev(02:45 EST) = (%v, %v), want 02:30 EST", p1, ok)
	}
}

func TestMidnightDSTSpringForwardNoInfiniteLoop(t *testing.T) {
	t.Parallel()

	sched, err := Parse("0 9 * * MON-FRI")
	if err != nil {
		t.Fatal(err)
	}
	for _, tz := range []string{"America/Havana", "America/Santiago", "America/Asuncion", "Asia/Beirut"} {
		loc, lerr := LoadLocation(tz)
		if lerr != nil {
			continue
		}
		// Start on Saturday 2026-03-07 before Cuba's midnight spring-forward on 2026-03-08 00:00.
		start := time.Date(2026, 3, 7, 12, 0, 0, 0, loc)
		next, ok := sched.Next(start)
		if !ok || !next.After(start) {
			t.Fatalf("%s: Next(%v) = (%v, %v), want valid instant after start", tz, start, next, ok)
		}
		prev, ok := sched.Prev(next.Add(-time.Minute))
		if !ok || !prev.Before(next) {
			t.Fatalf("%s: Prev(%v) = (%v, %v), want valid instant before next", tz, next, prev, ok)
		}
	}
}

func TestSubHourDSTSpringForwardPrevBetween(t *testing.T) {
	t.Parallel()

	loc, err := LoadLocation("Australia/Lord_Howe")
	if err != nil {
		t.Skipf("Australia/Lord_Howe tzdata unavailable: %v", err)
	}
	// On 2026-10-04 Australia/Lord_Howe springs forward 30m: 01:59 +10:30 -> 02:30 +11:00.
	sched, err := Parse("55 1 * * *")
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 10, 4, 1, 55, 0, 0, loc) // 15:25 UTC
	now := want.Add(10 * time.Minute)                // 15:35 UTC = 02:35 +11:00
	got, ok := sched.Prev(now)
	if !ok || !got.Equal(want) {
		t.Fatalf("Prev(%v) = (%v, %v), want %v", now, got, ok, want)
	}
}

func TestBoundedCacheEvictionAndConcurrency(t *testing.T) {
	t.Parallel()

	cache := newBoundedCache[int](8)
	for i := range 32 {
		cache.put(fmt.Sprintf("k-%d", i), i)
	}
	if got := cache.len(); got != 8 {
		t.Fatalf("boundedCache len = %d, want 8", got)
	}
	// Oldest entries should be evicted; latest 8 should remain.
	if _, ok := cache.get("k-0"); ok {
		t.Fatal("expected k-0 to be evicted")
	}
	if v, ok := cache.get("k-31"); !ok || v != 31 {
		t.Fatalf("expected k-31=31 to remain cached, got (%d, %v)", v, ok)
	}

	// Concurrent Parse + LoadLocation under -race.
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			expr := fmt.Sprintf("%d 9 * * MON-FRI", g%60)
			for range 50 {
				s, err := Parse(expr)
				if err != nil {
					t.Errorf("Parse(%q): %v", expr, err)
					return
				}
				loc, err := LoadLocation(testShanghaiTZ)
				if err != nil {
					t.Errorf("LoadLocation: %v", err)
					return
				}
				s.Next(time.Date(2026, 7, 10, 8, 0, 0, 0, loc))
			}
		})
	}
	wg.Wait()
}

func BenchmarkParseCached(b *testing.B) {
	const expr = "0 9 * * MON-FRI"
	if _, err := Parse(expr); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := Parse(expr); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLoadLocationCached(b *testing.B) {
	if _, err := LoadLocation(testShanghaiTZ); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := LoadLocation(testShanghaiTZ); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNextAndPrev(b *testing.B) {
	loc, err := LoadLocation(testShanghaiTZ)
	if err != nil {
		b.Fatal(err)
	}
	sched, err := Parse("0 9 * * MON-FRI")
	if err != nil {
		b.Fatal(err)
	}
	ref := time.Date(2026, 7, 10, 10, 0, 0, 0, loc)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, _ = sched.Next(ref)
		_, _ = sched.Prev(ref)
	}
}

func TestScheduleNextHandlesMidHourDSTTransition(t *testing.T) {
	t.Parallel()
	// Pacific/Chatham springs forward by 45 minutes from 02:45 -> 03:30 on the
	// last Sunday of September (2026-09-27). Minute 50 of hour 2 does not exist,
	// so Next("50 2 * * *") from 2026-09-27 02:00 must advance past the 02:xx
	// hour without getting trapped at 02:00 -> +1h = 02:45 -> truncate = 02:00.
	chatham, err := LoadLocation("Pacific/Chatham")
	if err != nil {
		t.Skipf("Pacific/Chatham tzdata unavailable: %v", err)
	}
	sched, err := Parse("50 2 * * *")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	start := time.Date(2026, 9, 27, 2, 0, 0, 0, chatham)
	next, ok := sched.Next(start)
	if !ok {
		t.Fatal("Next(Pacific/Chatham spring-forward) returned ok=false")
	}
	want := time.Date(2026, 9, 28, 2, 50, 0, 0, chatham)
	if !next.Equal(want) {
		t.Fatalf("Next(Pacific/Chatham spring-forward) = %v, want %v", next, want)
	}
}
