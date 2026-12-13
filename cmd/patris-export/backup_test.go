package main

import (
	"testing"
	"time"
)

func TestBackupCalendarOvernightWindow(t *testing.T) {
	calendar, err := (backupCalendar{zone: "Asia/Tehran", window: "22:00-03:00", days: []string{"sat"}, weekly: true}).parse()
	if err != nil {
		t.Fatal(err)
	}
	samples := []struct{ stamp, day string }{
		{"2026-12-12T21:59:00+03:30", ""},
		{"2026-12-12T22:00:00+03:30", "2026-12-12"},
		{"2026-12-13T02:59:00+03:30", "2026-12-12"},
		{"2026-12-13T03:00:00+03:30", ""},
		{"2026-12-13T22:00:00+03:30", ""},
	}
	for _, sample := range samples {
		now, err := time.Parse(time.RFC3339, sample.stamp)
		if err != nil {
			t.Fatal(err)
		}
		slot, allowed := calendar.slot(now)
		if allowed != (sample.day != "") || slot.Day != sample.day || (allowed && !slot.WeeklyFull) {
			t.Errorf("%s: slot=%+v allowed=%t", sample.stamp, slot, allowed)
		}
	}
}
