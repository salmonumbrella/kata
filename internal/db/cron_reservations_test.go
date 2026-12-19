package db_test

import (
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/cron"
	"go.kenn.io/kata/internal/db"
)

// Equivalent instants must compete for one key at every UTC offset.
func FuzzCronReservationInstant(f *testing.F) {
	f.Add(int64(1800000000123456789), int16(-480))
	f.Add(int64(0), int16(345))
	f.Fuzz(func(t *testing.T, nanos int64, minutes int16) {
		due := time.Unix(0, nanos).UTC()
		local := due.In(time.FixedZone("adapter", int(minutes%840)*60))
		key, parsed, err := db.CanonicalCronOccurrence(local.Format(time.RFC3339Nano))
		require.NoError(t, err)
		require.Equal(t, due, parsed)
		require.Equal(t, due.Format(time.RFC3339Nano), key)
	})
}

func TestCronReservationPortableInstants(t *testing.T) {
	for _, key := range []string{"2030-01-02T03:04:05.1234567899Z", "2030-01-02T03:04:05+24:00", "2030-01-02T03:04:05,01Z", "request:foo", "now"} {
		_, _, err := db.CanonicalCronOccurrence(key)
		require.Error(t, err, key)
	}
	// Simulate two adapters following the shared-anchor and shared-zone rules.
	created := time.Date(2030, 1, 2, 12, 0, 0, 123000000, time.UTC)
	floating, err := cron.ParseCron("0 9 * * *")
	require.NoError(t, err)
	zone, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	every, err := cron.ParseCron("@every 5m")
	require.NoError(t, err)
	for _, host := range []struct {
		zone    string
		started time.Duration
	}{{"Asia/Tokyo", time.Minute}, {"America/Los_Angeles", 4 * time.Minute}} {
		loc, err := time.LoadLocation(host.zone)
		require.NoError(t, err)
		anchor := created.In(loc)
		started := anchor.Add(host.started)
		interval, _, err := db.CanonicalCronOccurrence(anchor.Add(5 * time.Minute).Format(time.RFC3339Nano))
		require.NoError(t, err)
		require.Equal(t, "2030-01-02T12:05:00.123Z", interval)
		descriptor, _, err := db.CanonicalCronOccurrence(every.Next(anchor).Format(time.RFC3339Nano))
		require.NoError(t, err)
		require.Equal(t, "2030-01-02T12:05:00Z", descriptor)
		wall := floating.Next(started.In(zone))
		key, _, err := db.CanonicalCronOccurrence(wall.In(loc).Format(time.RFC3339Nano))
		require.NoError(t, err)
		require.Equal(t, "2030-01-02T14:00:00Z", key)
	}
}
