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

// Package cron implements a zero-dependency standard 5-field Vixie cron parser,
// validator, and schedule evaluator with bounded lock-free read caches for
// parsed schedules and IANA time zones.
package cron

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// maxCachedSchedules bounds the in-memory parsed Schedule cache.
	maxCachedSchedules = 4096
	// maxCachedLocations bounds the in-memory time.Location cache.
	maxCachedLocations = 1024
	// maxSearchYears bounds Next/Prev lookahead and lookback so impossible
	// dates such as February 31 terminate cleanly.
	maxSearchYears = 5
)

type fieldSpec struct {
	label string
	min   int
	max   int
	isDOW bool
	names map[string]int
}

var fieldSpecs = [5]fieldSpec{
	{label: "minute", min: 0, max: 59},
	{label: "hour", min: 0, max: 23},
	{label: "day-of-month", min: 1, max: 31},
	{label: "month", min: 1, max: 12, names: map[string]int{
		"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6,
		"JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12,
	}},
	{label: "day-of-week", min: 0, max: 7, isDOW: true, names: map[string]int{
		"SUN": 0, "MON": 1, "TUE": 2, "WED": 3, "THU": 4, "FRI": 5, "SAT": 6,
	}},
}

// Schedule is an immutable, timezone-independent compiled 5-field cron
// expression. Time zones are supplied via the time.Time argument passed to
// Matches, Next, Prev, and PrevBetween (e.g. now.In(loc)).
//
// Schedule values are safe for concurrent use by multiple goroutines.
type Schedule struct {
	minute  uint64
	hour    uint32
	dom     uint32
	month   uint16
	dow     uint8
	domWild bool
	dowWild bool
}

// boundedCache provides lock-free reads via sync.Map with strictly bounded
// FIFO eviction on inserts. Only valid entries are stored.
type boundedCache[V any] struct {
	entries sync.Map
	mu      sync.Mutex
	ring    []string
	head    int
	maxSize int
}

func newBoundedCache[V any](maxSize int) *boundedCache[V] {
	return &boundedCache[V]{
		ring:    make([]string, 0, min(maxSize, 64)),
		maxSize: maxSize,
	}
}

func (c *boundedCache[V]) get(key string) (V, bool) {
	if v, ok := c.entries.Load(key); ok {
		return v.(V), true
	}
	var zero V
	return zero, false
}

func (c *boundedCache[V]) put(key string, val V) V {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.entries.Load(key); ok {
		return existing.(V)
	}
	if c.maxSize > 0 {
		if len(c.ring) >= c.maxSize {
			evictKey := c.ring[c.head]
			c.entries.Delete(evictKey)
			c.ring[c.head] = key
			c.head = (c.head + 1) % c.maxSize
		} else {
			c.ring = append(c.ring, key)
		}
		c.entries.Store(key, val)
	}
	return val
}

func (c *boundedCache[V]) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.ring)
}

var (
	scheduleCache = newBoundedCache[*Schedule](maxCachedSchedules)
	locationCache = newBoundedCache[*time.Location](maxCachedLocations)
)

// Parse parses a standard 5-field cron expression ("minute hour dom month dow")
// and returns a cached immutable *Schedule. Repeated calls with the same
// expression hit the bounded lock-free cache.
func Parse(expr string) (*Schedule, error) {
	key := strings.TrimSpace(expr)
	if cached, ok := scheduleCache.get(key); ok {
		return cached, nil
	}
	sched, err := parseSchedule(key)
	if err != nil {
		return nil, err
	}
	return scheduleCache.put(key, sched), nil
}

// Validate validates a standard 5-field cron expression ("minute hour dom month dow")
// using the exact same rules as Parse without polluting the schedule cache on
// cache misses.
func Validate(expr string) error {
	key := strings.TrimSpace(expr)
	if _, ok := scheduleCache.get(key); ok {
		return nil
	}
	_, err := parseSchedule(key)
	return err
}

// LoadLocation resolves an IANA time zone name (e.g. "Asia/Shanghai", "UTC")
// using a bounded cache so tzdata is not re-read from disk on every reconcile.
// Empty string and "UTC" return time.UTC. "Local" is rejected so schedules are
// deterministic across controller pods.
func LoadLocation(tz string) (*time.Location, error) {
	trimmed := strings.TrimSpace(tz)
	if trimmed == "" || trimmed == "UTC" {
		return time.UTC, nil
	}
	if strings.EqualFold(trimmed, "local") {
		return nil, fmt.Errorf("timeZone must be an explicit IANA time zone name, not %q", trimmed)
	}
	if cached, ok := locationCache.get(trimmed); ok {
		return cached, nil
	}
	loc, err := time.LoadLocation(trimmed)
	if err != nil {
		return nil, err
	}
	return locationCache.put(trimmed, loc), nil
}

func parseSchedule(expr string) (*Schedule, error) {
	parts := strings.Fields(expr)
	if len(parts) != 5 {
		return nil, fmt.Errorf("expected standard 5-field cron expression (minute hour dom month dow), got %d field(s)", len(parts))
	}
	var bits [5]uint64
	for i, part := range parts {
		mask, err := parseFieldMask(part, fieldSpecs[i])
		if err != nil {
			return nil, fmt.Errorf("invalid %s field %q: %w", fieldSpecs[i].label, part, err)
		}
		bits[i] = mask
	}
	return &Schedule{
		minute:  bits[0],
		hour:    uint32(bits[1]),
		dom:     uint32(bits[2]),
		month:   uint16(bits[3]),
		dow:     uint8(bits[4]),
		domWild: strings.HasPrefix(parts[2], "*"),
		dowWild: strings.HasPrefix(parts[4], "*"),
	}, nil
}

func parseFieldMask(raw string, spec fieldSpec) (uint64, error) {
	var mask uint64
	for item := range strings.SplitSeq(raw, ",") {
		if item == "" {
			return 0, fmt.Errorf("empty list element")
		}
		itemMask, err := parseItemMask(item, spec)
		if err != nil {
			return 0, err
		}
		mask |= itemMask
	}
	if mask == 0 {
		return 0, fmt.Errorf("empty schedule field %q", raw)
	}
	return mask, nil
}

func parseItemMask(item string, spec fieldSpec) (uint64, error) {
	rangeExpr, stepExpr, hasStep := strings.Cut(item, "/")
	step := 1
	if hasStep {
		if strings.Contains(stepExpr, "/") || stepExpr == "" {
			return 0, fmt.Errorf("invalid step in %q", item)
		}
		parsedStep, err := strconv.Atoi(stepExpr)
		if err != nil || parsedStep < 1 || parsedStep > spec.max {
			return 0, fmt.Errorf("step %q must be between 1 and %d", stepExpr, spec.max)
		}
		step = parsedStep
	}

	wildMax := spec.max
	if spec.isDOW {
		wildMax = 6
	}
	if rangeExpr == "*" {
		return buildMask(spec.min, wildMax, step, spec.isDOW), nil
	}
	if startRaw, endRaw, hasDash := strings.Cut(rangeExpr, "-"); hasDash {
		if strings.Contains(endRaw, "-") {
			return 0, fmt.Errorf("invalid range %q", rangeExpr)
		}
		start, err := parseAtom(startRaw, spec)
		if err != nil {
			return 0, err
		}
		end, err := parseAtom(endRaw, spec)
		if err != nil {
			return 0, err
		}
		if start > end {
			return 0, fmt.Errorf("range start %d exceeds end %d", start, end)
		}
		return buildMask(start, end, step, spec.isDOW), nil
	}
	val, err := parseAtom(rangeExpr, spec)
	if err != nil {
		return 0, err
	}
	if !hasStep {
		return buildMask(val, val, 1, spec.isDOW), nil
	}
	if spec.isDOW && val == 7 {
		val = 0
	}
	return buildMask(val, wildMax, step, spec.isDOW), nil
}

func parseAtom(tok string, spec fieldSpec) (int, error) {
	if tok == "" {
		return 0, fmt.Errorf("empty value")
	}
	if spec.names != nil {
		if v, ok := spec.names[strings.ToUpper(tok)]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(tok)
	if err != nil {
		return 0, fmt.Errorf("%q is not a valid value", tok)
	}
	if v < spec.min || v > spec.max {
		return 0, fmt.Errorf("value %d out of range [%d, %d]", v, spec.min, spec.max)
	}
	return v, nil
}

func buildMask(start, end, step int, isDOW bool) uint64 {
	var mask uint64
	for v := start; v <= end; {
		bit := v
		if isDOW && bit == 7 {
			bit = 0
		}
		mask |= 1 << uint(bit)
		if end-v < step {
			break
		}
		v += step
	}
	return mask
}

func (s *Schedule) matchMonth(m int) bool {
	return s.month&(1<<uint(m)) != 0
}

func (s *Schedule) matchDay(dom, dow int) bool {
	domMatch := s.dom&(1<<uint(dom)) != 0
	dowMatch := s.dow&(1<<uint(dow)) != 0
	if s.domWild || s.dowWild {
		return domMatch && dowMatch
	}
	// Standard Vixie cron OR semantics when both dom and dow are restricted.
	return domMatch || dowMatch
}

func (s *Schedule) matchHour(h int) bool {
	return s.hour&(1<<uint(h)) != 0
}

func (s *Schedule) matchMinute(m int) bool {
	return s.minute&(1<<uint(m)) != 0
}

// Matches reports whether t (evaluated in t.Location()) satisfies the 5-field
// cron schedule at minute granularity.
func (s *Schedule) Matches(t time.Time) bool {
	if s == nil {
		return false
	}
	return s.matchMonth(int(t.Month())) &&
		s.matchDay(t.Day(), int(t.Weekday())) &&
		s.matchHour(t.Hour()) &&
		s.matchMinute(t.Minute())
}

// Next returns the earliest scheduled instant strictly after after, evaluated
// in after.Location() (defaulting to UTC when nil). Returns (zero, false) if
// no match occurs within 5 years (e.g. impossible dates like Feb 31).
func (s *Schedule) Next(after time.Time) (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	loc := after.Location()
	if loc == nil {
		loc = time.UTC
	}
	t := after.UTC().Truncate(time.Minute).Add(time.Minute).In(loc)
	maxYear := t.Year() + maxSearchYears
	for t.Year() <= maxYear {
		if !s.matchMonth(int(t.Month())) {
			t = advanceToNextMonth(t, loc)
			continue
		}
		if !s.matchDay(t.Day(), int(t.Weekday())) {
			t = advanceToNextDay(t, loc)
			continue
		}
		if !s.matchHour(t.Hour()) {
			t = advanceAfterCurrentHour(t)
			continue
		}
		if !s.matchMinute(t.Minute()) {
			t = t.Add(time.Minute)
			continue
		}
		return t, true
	}
	return time.Time{}, false
}

// advanceAfterCurrentHour returns the earliest instant strictly after t that
// falls in a subsequent local hour. On normal hours this is t+(60-t.Minute())m;
// across non-:00 DST spring-forward transitions (e.g. Pacific/Chatham 02:45 -> 03:45),
// fewer than 60-t.Minute() real minutes remain in t's local hour, so the naive
// jump overshoots valid post-transition minutes (03:45..03:59) and must clamp back.
func advanceAfterCurrentHour(t time.Time) time.Time {
	cand := t.Add(time.Duration(60-t.Minute()) * time.Minute)
	_, offBefore := t.Zone()
	_, offAfter := cand.Zone()
	if offAfter > offBefore {
		adjusted := cand.Add(-time.Duration(offAfter-offBefore) * time.Second)
		if adjusted.After(t) && (adjusted.Hour() != t.Hour() || adjusted.Day() != t.Day()) {
			return adjusted
		}
		for cur := t.Add(time.Minute); !cur.After(cand); cur = cur.Add(time.Minute) {
			if cur.Hour() != t.Hour() || cur.Day() != t.Day() {
				return cur
			}
		}
	}
	return cand
}

// advanceToNextMonth returns the earliest valid local instant on or after the
// 1st of the next calendar month strictly after t, safely handling timezones
// where midnight 00:00 does not exist due to a DST spring-forward transition.
func advanceToNextMonth(t time.Time, loc *time.Location) time.Time {
	noon := time.Date(t.Year(), t.Month(), 1, 12, 0, 0, 0, loc).AddDate(0, 1, 0)
	return firstValidInstantOfDay(noon.Year(), noon.Month(), noon.Day(), t, loc)
}

// advanceToNextDay returns the earliest valid local instant on the next
// calendar day strictly after t, preventing infinite loops on midnight-DST
// transitions (e.g. America/Havana, America/Santiago) where time.Date(..., d+1, 0, 0)
// resolves back to 23:00 on day d.
func advanceToNextDay(t time.Time, loc *time.Location) time.Time {
	noon := time.Date(t.Year(), t.Month(), t.Day(), 12, 0, 0, 0, loc).AddDate(0, 0, 1)
	return firstValidInstantOfDay(noon.Year(), noon.Month(), noon.Day(), t, loc)
}

func firstValidInstantOfDay(year int, month time.Month, day int, after time.Time, loc *time.Location) time.Time {
	cand := time.Date(year, month, day, 0, 0, 0, 0, loc)
	for !cand.After(after) || cand.Year() != year || cand.Month() != month || cand.Day() != day {
		cand = cand.Add(time.Hour)
	}
	// Backtrack minute-by-minute if a sub-hour DST jump occurred, keeping strictly > after.
	for prev := cand.Add(-time.Minute); prev.After(after) && prev.Year() == year && prev.Month() == month && prev.Day() == day; prev = cand.Add(-time.Minute) {
		cand = prev
	}
	return cand
}

// Prev returns the most recent scheduled instant at or before atOrBefore,
// evaluated in atOrBefore.Location() (defaulting to UTC when nil). Returns
// (zero, false) if no match occurred within the prior 5 years.
func (s *Schedule) Prev(atOrBefore time.Time) (time.Time, bool) {
	return s.PrevBetween(time.Time{}, atOrBefore)
}

// PrevBetween returns the most recent scheduled instant t satisfying
// earliest <= t <= atOrBefore, evaluated in atOrBefore.Location() (defaulting
// to UTC when nil). When earliest is zero, the lookback is bounded to 5 years.
func (s *Schedule) PrevBetween(earliest, atOrBefore time.Time) (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	hasFloor := !earliest.IsZero()
	if hasFloor && atOrBefore.Before(earliest) {
		return time.Time{}, false
	}
	loc := atOrBefore.Location()
	if loc == nil {
		loc = time.UTC
	}
	t := atOrBefore.UTC().Truncate(time.Minute).In(loc)
	minYear := t.Year() - maxSearchYears
	for t.Year() >= minYear {
		if hasFloor && t.Before(earliest) {
			return time.Time{}, false
		}
		if !s.matchMonth(int(t.Month())) {
			t = retreatToPrevMonth(t, loc)
			continue
		}
		if !s.matchDay(t.Day(), int(t.Weekday())) {
			t = retreatToPrevDay(t, loc)
			continue
		}
		if !s.matchHour(t.Hour()) {
			t = retreatBeforeCurrentHour(t)
			continue
		}
		if !s.matchMinute(t.Minute()) {
			t = t.Add(-time.Minute)
			continue
		}
		return t, true
	}
	return time.Time{}, false
}

// retreatBeforeCurrentHour returns the latest instant strictly before t that
// falls in an earlier local hour. On normal hours this is t-(t.Minute()+1)m;
// across sub-hour DST spring-forward jumps (e.g. Australia/Lord_Howe +30m),
// fewer than t.Minute() real minutes elapsed in t's local hour, so the naive
// jump overshoots valid minutes in the preceding hour and must be clamped back.
func retreatBeforeCurrentHour(t time.Time) time.Time {
	cand := t.Add(-time.Duration(t.Minute()+1) * time.Minute)
	_, offBefore := t.Zone()
	_, offAfter := cand.Zone()
	if offAfter < offBefore {
		adjusted := cand.Add(time.Duration(offBefore-offAfter) * time.Second)
		if adjusted.Before(t) && (adjusted.Hour() != t.Hour() || adjusted.Day() != t.Day()) {
			return adjusted
		}
		for cur := t.Add(-time.Minute); !cur.Before(cand); cur = cur.Add(-time.Minute) {
			if cur.Hour() != t.Hour() || cur.Day() != t.Day() {
				return cur
			}
		}
	}
	return cand
}

func retreatToPrevMonth(t time.Time, loc *time.Location) time.Time {
	noon := time.Date(t.Year(), t.Month(), 1, 12, 0, 0, 0, loc).AddDate(0, 0, -1)
	return lastValidInstantOfDay(noon.Year(), noon.Month(), noon.Day(), t, loc)
}

func retreatToPrevDay(t time.Time, loc *time.Location) time.Time {
	noon := time.Date(t.Year(), t.Month(), t.Day(), 12, 0, 0, 0, loc).AddDate(0, 0, -1)
	return lastValidInstantOfDay(noon.Year(), noon.Month(), noon.Day(), t, loc)
}

func lastValidInstantOfDay(year int, month time.Month, day int, before time.Time, loc *time.Location) time.Time {
	// Derive the last valid instant of (year, month, day) by stepping backward
	// 1 minute from the first valid instant of the next calendar day. This
	// handles midnight DST fall-back days where 23:00..23:59 occurs twice.
	nextNoon := time.Date(year, month, day, 12, 0, 0, 0, loc).AddDate(0, 0, 1)
	nextStart := firstValidInstantOfDay(nextNoon.Year(), nextNoon.Month(), nextNoon.Day(), time.Time{}, loc)
	cand := nextStart.Add(-time.Minute)
	for !cand.Before(before) {
		cand = cand.Add(-time.Minute)
	}
	return cand
}
