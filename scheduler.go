package main

import (
	"context"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------- cron expression parser ----------
//
// Standard 5-field cron: minute hour day-of-month month day-of-week
// Supports *, lists (1,5), ranges (1-5), steps (*/15, 0-30/5, 10/5), month and
// weekday names (jan, mon), Sunday as 0 or 7, and the macros @hourly @daily
// @midnight @weekly @monthly @yearly @annually.

type Cron struct {
	min, hour, dom, month, dow uint64
	domStar, dowStar           bool
}

var cronMacros = map[string]string{
	"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *",
	"@weekly": "0 0 * * 0", "@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *",
}

var monthNames = map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
var dowNames = map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}

func ParseCron(expr string) (*Cron, error) {
	expr = strings.TrimSpace(strings.ToLower(expr))
	if m, ok := cronMacros[expr]; ok {
		expr = m
	}
	f := strings.Fields(expr)
	if len(f) != 5 {
		return nil, fmt.Errorf("cron needs 5 fields (minute hour day month weekday), got %d", len(f))
	}
	c := &Cron{domStar: f[2] == "*", dowStar: f[4] == "*"}
	var err error
	if c.min, err = parseField(f[0], 0, 59, nil); err != nil {
		return nil, fmt.Errorf("minute: %w", err)
	}
	if c.hour, err = parseField(f[1], 0, 23, nil); err != nil {
		return nil, fmt.Errorf("hour: %w", err)
	}
	if c.dom, err = parseField(f[2], 1, 31, nil); err != nil {
		return nil, fmt.Errorf("day-of-month: %w", err)
	}
	if c.month, err = parseField(f[3], 1, 12, monthNames); err != nil {
		return nil, fmt.Errorf("month: %w", err)
	}
	if c.dow, err = parseField(f[4], 0, 7, dowNames); err != nil {
		return nil, fmt.Errorf("weekday: %w", err)
	}
	if c.dow&(1<<7) != 0 { // 7 == Sunday
		c.dow |= 1
	}
	if !c.possible() {
		return nil, fmt.Errorf("this date never comes: none of the chosen months has that day (for example 31 February)")
	}
	return c, nil
}

// possible is false for dates that don't exist, such as 31 February. A
// restricted weekday always matches at some point, because of the either-day
// rule in Matches.
func (c *Cron) possible() bool {
	if c.domStar || !c.dowStar {
		return true
	}
	longest := [...]int{1: 31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}
	for m := 1; m <= 12; m++ {
		days := uint64(1)<<uint(longest[m]+1) - 1
		if c.month&(1<<uint(m)) != 0 && c.dom&days != 0 {
			return true
		}
	}
	return false
}

func parseValue(s string, names map[string]int) (int, error) {
	if v, ok := names[s]; ok {
		return v, nil
	}
	return strconv.Atoi(s)
}

func parseField(field string, lo, hi int, names map[string]int) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(field, ",") {
		rng, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("bad step %q", part)
			}
			step = n
		}
		start, end := lo, hi
		switch {
		case rng == "*":
		case strings.Contains(rng, "-"):
			a, b, _ := strings.Cut(rng, "-")
			var err1, err2 error
			start, err1 = parseValue(a, names)
			end, err2 = parseValue(b, names)
			if err1 != nil || err2 != nil {
				return 0, fmt.Errorf("bad range %q", part)
			}
		default:
			v, err := parseValue(rng, names)
			if err != nil {
				return 0, fmt.Errorf("bad value %q", part)
			}
			start = v
			if !hasStep {
				end = v
			}
		}
		if start < lo || end > hi || start > end {
			return 0, fmt.Errorf("%q out of range %d-%d", part, lo, hi)
		}
		for v := start; v <= end; v += step {
			bits |= 1 << uint(v)
		}
	}
	return bits, nil
}

func (c *Cron) Matches(t time.Time) bool {
	return c.min&(1<<uint(t.Minute())) != 0 && c.hour&(1<<uint(t.Hour())) != 0 && c.month&(1<<uint(t.Month())) != 0 && c.dayMatches(t)
}

func (c *Cron) dayMatches(t time.Time) bool {
	domOK := c.dom&(1<<uint(t.Day())) != 0
	dowOK := c.dow&(1<<uint(t.Weekday())) != 0
	// Vixie-cron rule: if both day fields are restricted, either may match.
	if !c.domStar && !c.dowStar {
		return domOK || dowOK
	}
	return domOK && dowOK
}

// Next returns the next matching minute after t. It skips whole months, days
// and hours that can't match, and looks nine years ahead: 29 February can be
// eight years away (2096 to 2104). The zero time means nothing was found.
func (c *Cron) Next(t time.Time) time.Time {
	t = t.Truncate(time.Minute).Add(time.Minute)
	for end := t.AddDate(9, 0, 0); t.Before(end); {
		switch {
		case c.month&(1<<uint(t.Month())) == 0 || !c.dayMatches(t):
			t = nextDay(t)
		case c.hour&(1<<uint(t.Hour())) == 0:
			t = t.Add(time.Duration(60-t.Minute()) * time.Minute)
		case c.min&(1<<uint(t.Minute())) == 0:
			t = t.Add(time.Minute)
		default:
			return t
		}
	}
	return time.Time{}
}

// nextDay is the first minute of the following day. In a few time zones the
// clock change skips midnight, so that is not always 00:00.
func nextDay(t time.Time) time.Time {
	n := time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, t.Location())
	for !n.After(t) || n.Day() == t.Day() {
		n = n.Add(time.Minute)
	}
	return n
}

// ---------- scheduler loop ----------

var runningSchedules sync.Map

// runScheduler wakes exactly at each minute boundary (local time), so no
// minute is ever skipped or run twice.
func (a *App) runScheduler(ctx context.Context) {
	for {
		now := time.Now()
		next := now.Truncate(time.Minute).Add(time.Minute)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next) + 200*time.Millisecond):
		}
		rows, err := a.store.Query("SELECT * FROM schedules WHERE is_active = 1")
		if err != nil {
			continue
		}
		for _, s := range rows {
			c, err := ParseCron(fmt.Sprint(s["cron_pattern"]))
			if err != nil || !c.Matches(next) {
				continue
			}
			go a.ExecuteSchedule(context.Background(), s)
		}
	}
}

// ExecuteSchedule runs one schedule now and stores its result.
func (a *App) ExecuteSchedule(ctx context.Context, s map[string]any) string {
	id := fmt.Sprint(s["id"])
	if _, busy := runningSchedules.LoadOrStore(id, true); busy {
		return "Skipped: previous run still in progress."
	}
	defer runningSchedules.Delete(id)

	name := fmt.Sprint(s["name"])
	cmd := strings.TrimSpace(fmt.Sprint(s["command"]))
	a.event("CRON", "schedule."+name, "RUNNING SCHEDULE '"+name+"': "+clip(cmd, 120), 30, "running")

	var result string
	status := "complete"
	if raw, ok := strings.CutPrefix(cmd, "shell:"); ok {
		priv := privilegedMembership()
		if !a.cfg.AllowShell {
			result, status = "Blocked: set ALLOW_ARBITRARY_SHELL=1 in .env to allow shell: schedules.", "error"
		} else if len(priv) > 0 && !a.cfg.AllowShellPrivileged {
			// G12: in the docker/libvirt group (or as root) a shell command is a
			// route to root on this machine.
			result, status = "Blocked: this service has root-equivalent access ("+strings.Join(priv, ", ")+
				"). Remove it from those groups, or set ALLOW_SHELL_WITH_PRIVILEGED_GROUPS=1 if you accept that risk.", "error"
		} else {
			cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			var ok bool
			if runtime.GOOS == "windows" {
				result, ok = runCtx(cctx, "cmd", "/c", strings.TrimSpace(raw))
			} else {
				result, ok = runCtx(cctx, "sh", "-c", strings.TrimSpace(raw))
			}
			cancel()
			if result == "" {
				result = "OK"
			}
			if !ok {
				status = "error"
			}
		}
	} else {
		prompt := strings.TrimSpace(strings.TrimPrefix(cmd, "muse:"))
		res := a.ai.DispatchNoTask(ctx, DispatchRequest{Prompt: prompt})
		result = firstNonEmpty(res.Answer, "Executed")
		if res.Status != "completed" { // failed, or a step was not approved
			status = "error"
		}
	}
	result = clip(result, 4000)
	a.store.Exec("UPDATE schedules SET last_run_at = ?, last_result = ? WHERE id = ?", nowISO(), result, s["id"])
	a.store.Log("CRON", fmt.Sprintf("Executed schedule '%s': %s", name, clip(result, 140)))
	a.event("CRON", "schedule."+name, "SCHEDULE '"+name+"' FINISHED: "+clip(result, 160), 100, status)
	a.hub.Changed("schedules")
	return result
}
