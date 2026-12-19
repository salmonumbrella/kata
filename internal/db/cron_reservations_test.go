package db_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
}
