package relay

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/cmd/relay/relay/models"
	"github.com/bluesky-social/indigo/util/cliutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// statementCounter is a gorm logger that counts the SQL statements sent to the database.
type statementCounter struct {
	logger.Interface
	n atomic.Int64
}

func (c *statementCounter) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	c.n.Add(1)
}

// hostDBs returns empty host tables to run a test against: in-memory SQLite always, and
// Postgres too when RELAY_TEST_POSTGRES_URL is set, since production relays run on Postgres.
// The Postgres database is opened the way the relay opens it, and its host table is
// dropped and recreated.
func hostDBs(t *testing.T) map[string]*gorm.DB {
	t.Helper()
	_, sqliteDB := testRelayWithHostDB(t)
	dbs := map[string]*gorm.DB{"sqlite": sqliteDB}

	if dsn := os.Getenv("RELAY_TEST_POSTGRES_URL"); dsn != "" {
		db, err := cliutil.SetupDatabase(dsn, 4)
		require.NoError(t, err)
		require.NoError(t, db.Migrator().DropTable(&models.Host{}))
		require.NoError(t, db.AutoMigrate(&models.Host{}))
		t.Cleanup(func() {
			_ = db.Migrator().DropTable(&models.Host{})
			if sqlDB, err := db.DB(); err == nil {
				_ = sqlDB.Close()
			}
		})
		dbs["postgres"] = db
	}
	return dbs
}

func TestPersistHostCursors(t *testing.T) {
	for name, db := range hostDBs(t) {
		t.Run(name, func(t *testing.T) {
			r := &Relay{db: db}
			ctx := context.Background()

			hosts := []models.Host{
				{Hostname: "active.example.com", Status: models.HostStatusActive, LastSeq: 10},
				{Hostname: "idle.example.com", Status: models.HostStatusIdle, LastSeq: 20},
				{Hostname: "offline.example.com", Status: models.HostStatusOffline, LastSeq: 30},
				{Hostname: "banned.example.com", Status: models.HostStatusBanned, LastSeq: 40},
				{Hostname: "throttled.example.com", Status: models.HostStatusThrottled, LastSeq: 50},
				{Hostname: "no-cursor-yet.example.com", Status: models.HostStatusIdle, LastSeq: 60},
				{Hostname: "not-subscribed.example.com", Status: models.HostStatusIdle, LastSeq: 70},
			}
			for i := range hosts {
				require.NoError(t, db.Create(&hosts[i]).Error)
			}

			cursors := []HostCursor{
				{HostID: hosts[0].ID, LastSeq: 11},
				{HostID: hosts[1].ID, LastSeq: 21},
				{HostID: hosts[2].ID, LastSeq: 31},
				{HostID: hosts[3].ID, LastSeq: 41},
				{HostID: hosts[4].ID, LastSeq: 51},
				// no event received since the subscription started: nothing to persist
				{HostID: hosts[5].ID, LastSeq: -1},
			}
			require.NoError(t, r.PersistHostCursors(ctx, &cursors))

			want := map[string]struct {
				seq    int64
				status models.HostStatus
			}{
				"active.example.com":         {11, models.HostStatusActive},
				"idle.example.com":           {21, models.HostStatusActive},
				"offline.example.com":        {31, models.HostStatusActive},
				"banned.example.com":         {41, models.HostStatusBanned},
				"throttled.example.com":      {51, models.HostStatusThrottled},
				"no-cursor-yet.example.com":  {60, models.HostStatusIdle},
				"not-subscribed.example.com": {70, models.HostStatusIdle},
			}
			var got []models.Host
			require.NoError(t, db.Find(&got).Error)
			require.Len(t, got, len(want))
			for _, h := range got {
				assert.Equal(t, want[h.Hostname].seq, h.LastSeq, "last_seq of %s", h.Hostname)
				assert.Equal(t, want[h.Hostname].status, h.Status, "status of %s", h.Hostname)
			}
		})
	}
}

// The relay's database can be a network round trip away. Persisting cursors used to
// cost one round trip per host, inside a transaction that held a lock on every host
// row it had touched until the end: about 35 seconds for ~3,600 hosts at 17 ms. New
// accounts increment the same rows, so they queued behind it and drained the
// connection pool, which stalled all ingest. The statement count has to stay flat
// as the number of hosts grows.
func TestPersistHostCursorsStatementsDoNotScaleWithHosts(t *testing.T) {
	for name, db := range hostDBs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()

			const numHosts = 2500
			cursors := make([]HostCursor, 0, numHosts)
			for i := 0; i < numHosts; i++ {
				h := models.Host{Hostname: fmt.Sprintf("pds%04d.example.com", i), Status: models.HostStatusIdle}
				require.NoError(t, db.Create(&h).Error)
				cursors = append(cursors, HostCursor{HostID: h.ID, LastSeq: int64(1000 + i)})
			}

			counter := &statementCounter{Interface: logger.Discard}
			r := &Relay{db: db.Session(&gorm.Session{Logger: counter})}
			require.NoError(t, r.PersistHostCursors(ctx, &cursors))

			assert.LessOrEqual(t, counter.n.Load(), int64(10), "SQL statements to persist %d cursors", numHosts)

			var hosts []models.Host
			require.NoError(t, db.Order("id").Find(&hosts).Error)
			require.Len(t, hosts, numHosts)
			for i, h := range hosts {
				assert.Equal(t, int64(1000+i), h.LastSeq, "last_seq of %s", h.Hostname)
				assert.Equal(t, models.HostStatusActive, h.Status, "status of %s", h.Hostname)
			}
		})
	}
}
