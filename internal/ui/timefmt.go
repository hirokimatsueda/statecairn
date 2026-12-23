package ui

import (
	"fmt"
	"html/template"
	"time"
)

// Times are shown relative to now ("3 hours ago"), which is right in every
// time zone without knowing the browser's, and the UI has no script to
// learn it (the log page aside). The exact time, in UTC, is in the
// element's title and datetime.

// now is time.Now; tests replace it.
var now = time.Now

// templateFuncs are the functions the templates may call.
var templateFuncs = template.FuncMap{"ago": ago}

// ago renders t (a time.Time or *time.Time; nil renders nothing) as a
// <time> element with the relative time as its text.
func ago(v any) template.HTML {
	var t time.Time
	switch x := v.(type) {
	case time.Time:
		t = x
	case *time.Time:
		if x == nil {
			return ""
		}
		t = *x
	default:
		return ""
	}
	t = t.UTC()
	// Both values come from formatting a time: no characters that need
	// escaping in HTML.
	return template.HTML(fmt.Sprintf(`<time datetime="%s" title="%s">%s</time>`,
		t.Format(time.RFC3339), t.Format("2006-01-02 15:04:05 UTC"), relative(now().Sub(t))))
}

// relative says how long ago something happened that long ago.
func relative(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now" // also a time a little in the future (clock skew)
	case d < time.Hour:
		return ago1(int(d/time.Minute), "minute")
	case d < 24*time.Hour:
		return ago1(int(d/time.Hour), "hour")
	case d < 30*24*time.Hour:
		return ago1(int(d/(24*time.Hour)), "day")
	case d < 365*24*time.Hour:
		return ago1(int(d/(30*24*time.Hour)), "month")
	}
	return ago1(int(d/(365*24*time.Hour)), "year")
}

// ago1 says "1 hour ago" or "3 hours ago".
func ago1(n int, unit string) string {
	if n == 1 {
		return "1 " + unit + " ago"
	}
	return fmt.Sprintf("%d %ss ago", n, unit)
}
