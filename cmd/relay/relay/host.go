package relay

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/indigo/cmd/relay/relay/models"

	"gorm.io/gorm"
)

func (r *Relay) GetHost(ctx context.Context, hostname string) (*models.Host, error) {
	ctx, span := tracer.Start(ctx, "getHost")
	defer span.End()

	var host models.Host
	if err := r.db.WithContext(ctx).Model(models.Host{}).Where("hostname = ?", hostname).First(&host).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrHostNotFound
		}
		return nil, err
	}

	// TODO: is this further check needed?
	if host.ID == 0 {
		return nil, ErrHostNotFound
	}

	return &host, nil
}

func (r *Relay) GetHostByID(ctx context.Context, hostID uint64) (*models.Host, error) {
	ctx, span := tracer.Start(ctx, "getHostByID")
	defer span.End()

	var host models.Host
	if err := r.db.WithContext(ctx).First(&host, hostID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrHostNotFound
		}
		return nil, err
	}

	// TODO: is this further check needed?
	if host.ID == 0 {
		return nil, ErrHostNotFound
	}

	return &host, nil
}

// If `everActive` flag is true, then only hosts which have ever had a message received (seq > 0) are returned.
func (r *Relay) ListHosts(ctx context.Context, cursor int64, limit int, everActive bool) ([]*models.Host, error) {

	hosts := []*models.Host{}

	// filters for accounts which have seen at least one event
	// TODO: also filter based on status?
	clause := "id > ?"
	if everActive {
		clause = "id > ? AND last_seq > 0"
	}

	if err := r.db.WithContext(ctx).Model(&models.Host{}).Where(clause, cursor).Order("id").Limit(limit).Find(&hosts).Error; err != nil {
		return nil, err
	}
	return hosts, nil
}

func (r *Relay) UpdateHostStatus(ctx context.Context, hostID uint64, status models.HostStatus) error {
	return r.db.WithContext(ctx).Model(models.Host{}).Where("id = ?", hostID).Update("status", status).Error
}

func (r *Relay) UpdateHostAccountLimit(ctx context.Context, hostID uint64, accountLimit int64) error {

	if accountLimit < 0 {
		return fmt.Errorf("negative account limit")
	}

	host, err := r.GetHostByID(ctx, hostID)
	if err != nil {
		return err
	}

	r.Logger.Info("updating host account limit", "host", host.Hostname, "accountLimit", accountLimit, "previousAccountLimit", host.AccountLimit)

	if err := r.db.WithContext(ctx).Model(models.Host{}).Where("id = ?", hostID).Update("account_limit", accountLimit).Error; err != nil {
		return err
	}
	host.AccountLimit = accountLimit

	if r.Slurper.CheckIfSubscribed(host.Hostname) {
		if err := r.Slurper.UpdateLimiters(host.Hostname, accountLimit, host.Trusted); err != nil {
			return err
		}
	}

	// TODO: If limit decreased: potentially mark some "active" accounts as "host-throttled" (ordered by UID descending?)

	// runs whether or not the limit increased, so that re-applying a limit resumes an earlier run which was interrupted or partially failed. the new limit is already persisted, so this is detached from request cancellation (eg, an admin client disconnecting)
	_, err = r.UnthrottleHostAccounts(context.WithoutCancel(ctx), host)
	return err
}

// Marks "host-throttled" accounts on the host as "active" (ordered by UID ascending), for as many as the host's account limit has room for. Only accounts active upstream are considered; others are re-evaluated when they become active (see UnthrottleAccountIfHostHasRoom).
//
// Room is computed from the host's accounts as they are now, not from a change in limit, so running this again after an interrupted or partially failed run picks up where it left off. A failure on one account does not stop the others; the first failure is returned once all have been attempted.
//
// Returns the number of accounts marked active. Note that this isn't in a transaction: there is a small chance of race-conditions.
func (r *Relay) UnthrottleHostAccounts(ctx context.Context, host *models.Host) (int, error) {
	var unthrottled int64
	if err := r.db.WithContext(ctx).Model(models.Account{}).Where("host_id = ? AND status != ?", host.ID, models.AccountStatusHostThrottled).Count(&unthrottled).Error; err != nil {
		return 0, err
	}
	room := host.AccountLimit - unthrottled
	if room <= 0 {
		return 0, nil
	}

	// fetch accounts and update individually. this ensures that account cache is cleared for each (as well as any future code around account status changes)
	var accounts []models.Account
	if err := r.db.WithContext(ctx).Model(models.Account{}).Where("status = ? AND upstream_status = ? AND host_id = ?", models.AccountStatusHostThrottled, models.AccountStatusActive, host.ID).Order("uid ASC").Limit(int(room)).Find(&accounts).Error; err != nil {
		return 0, err
	}
	if len(accounts) == 0 {
		return 0, nil
	}
	r.Logger.Info("marking host-throttled accounts as active", "count", len(accounts), "room", room, "accountLimit", host.AccountLimit, "host", host.Hostname)

	var firstErr error
	count := 0
	for _, acc := range accounts {
		// defensive double-check
		if acc.Status != models.AccountStatusHostThrottled || acc.HostID != host.ID {
			continue
		}
		if err := r.UpdateAccountLocalStatus(ctx, syntax.DID(acc.DID), models.AccountStatusActive, true); err != nil {
			r.Logger.Error("failed to mark host-throttled account as active", "did", acc.DID, "host", host.Hostname, "err", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		count++
	}
	if firstErr != nil {
		return count, fmt.Errorf("marked %d of %d host-throttled accounts as active on %s: %w", count, len(accounts), host.Hostname, firstErr)
	}
	return count, nil
}

// cursorPersistChunk caps the hosts in one statement: each host takes three bind
// parameters, and SQLite allows 32,766 per statement (Postgres 65,535).
const cursorPersistChunk = 1000

// Persists all the host cursors. Also updates status to "active" for hosts which have a positive cursor.
//
// Every chunk of hosts costs two statements, and none of them run inside a transaction.
// The database can be a network round trip away: one statement per host, in a single
// transaction, took tens of seconds for a few thousand hosts and held a lock on every host
// row it had touched until the commit. New accounts increment those same rows
// (CreateAccountHost), so their transactions queued behind it, used up the connection
// pool, and stalled all ingest until the commit.
//
// Note that in some situations this may have partial success.
func (r *Relay) PersistHostCursors(ctx context.Context, cursors *[]HostCursor) error {
	batch := make([]HostCursor, 0, len(*cursors))
	for _, cur := range *cursors {
		if cur.LastSeq > 0 {
			batch = append(batch, cur)
		}
	}

	var errs []error
	for chunk := range slices.Chunk(batch, cursorPersistChunk) {
		ids := make([]uint64, len(chunk))
		args := make([]any, 0, 2*len(chunk)+1)
		var stmt strings.Builder
		stmt.WriteString("UPDATE host SET last_seq = CASE id")
		for i, cur := range chunk {
			ids[i] = cur.HostID
			// the cast gives the parameter a type: Postgres would infer text for a CASE result
			stmt.WriteString(" WHEN ? THEN CAST(? AS BIGINT)")
			args = append(args, cur.HostID, cur.LastSeq)
		}
		stmt.WriteString(" ELSE last_seq END WHERE id IN ?")
		args = append(args, ids)

		// always update the last_seq
		if err := r.db.WithContext(ctx).Exec(stmt.String(), args...).Error; err != nil {
			r.Logger.Error("failed to persist host cursors", "hosts", len(chunk), "err", err)
			errs = append(errs, fmt.Errorf("persisting cursors of %d hosts: %w", len(chunk), err))
		}
		// only update the host status to "active" if it was previously non-idle (but not banned; to avoid a race conditions)
		if err := r.db.WithContext(ctx).Model(models.Host{}).Where("id IN ?", ids).Where("status IN (?)", []string{"idle", "offline"}).UpdateColumn("status", models.HostStatusActive).Error; err != nil {
			r.Logger.Error("failed to persist host statuses", "hosts", len(chunk), "err", err)
			errs = append(errs, fmt.Errorf("marking %d hosts active: %w", len(chunk), err))
		}
	}
	return errors.Join(errs...)
}

// parses, normalizes, and validates a raw URL (HTTP or WebSocket) in to a hostname for subscriptions
//
// Hostnames must be DNS names, not IP addresses.
func ParseHostname(raw string) (hostname string, noSSL bool, err error) {

	// handle case of bare hostname
	if !strings.Contains(raw, "://") {
		if strings.HasPrefix(raw, "localhost:") {
			raw = "http://" + raw
		} else {
			raw = "https://" + raw
		}
	}

	u, err := url.Parse(raw)
	if err != nil {
		return "", false, fmt.Errorf("not a valid host URL: %w", err)
	}
	noSSL = false

	switch u.Scheme {
	case "https", "wss":
		// pass
	case "http", "ws":
		noSSL = true
	default:
		return "", false, fmt.Errorf("unsupported URL scheme: %s", u.Scheme)
	}

	// 'localhost' (exact string) is allowed *with* a required port number; SSL is optional
	if u.Hostname() == "localhost" {
		if u.Port() == "" || !strings.HasPrefix(u.Host, "localhost:") {
			return "", false, fmt.Errorf("port number is required for localhost")
		}
		return u.Host, noSSL, nil
	}

	// port numbers not allowed otherwise
	if u.Port() != "" {
		return "", false, fmt.Errorf("port number not allowed for non-local names")
	}

	// check it is a real hostname (eg, not IP address or single-word alias)
	// TODO: more SSRF protection here? eg disallow '.local'
	h, err := syntax.ParseHandle(u.Host)
	if err != nil {
		return "", false, fmt.Errorf("not a public hostname")
	}
	// lower-case in response
	return h.Normalize().String(), noSSL, nil
}

func IsTrustedHostname(hostname string, domains []string) bool {
	for _, d := range domains {
		if hostname == d {
			return true
		}
		if strings.HasPrefix(d, "*") && strings.HasSuffix(hostname, d[1:]) {
			return true
		}
	}
	return false
}
