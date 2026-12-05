package singlestore

import (
	"testing"
	"time"
)

func TestKeepsNewerTaskActivityAtStoredPrecision(t *testing.T) {
	base := time.Date(2026, 12, 5, 16, 0, 0, 123456000, time.UTC)
	older := taskActivityMark{at: base.Add(200 * time.Nanosecond), id: 10}
	newerAt := base.Add(100 * time.Nanosecond)
	if !keepsNewerTaskActivity(older, true, newerAt, 11) {
		t.Fatal("a later id at the same stored microsecond did not replace the earlier id")
	}
	if got := storedEventInstant(newerAt); got.Nanosecond()%1000 != 0 {
		t.Fatalf("stored instant %s kept a sub-microsecond fraction", got)
	}
	if !keepsNewerTaskActivity(older, true, base.Add(time.Microsecond), 9) {
		t.Fatal("a later stored microsecond did not replace the map entry")
	}
}
