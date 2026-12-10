package expiry

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"
)

type Config struct {
	DryRun        bool
	Interval      time.Duration
	BatchSize     int
	BatchPause    time.Duration
	GiftWrapGrace time.Duration
}

func DefaultConfig() Config {
	return Config{
		DryRun:        true,
		Interval:      time.Hour,
		BatchSize:     1000,
		BatchPause:    time.Second,
		GiftWrapGrace: 30 * 24 * time.Hour,
	}
}

type KindCount struct {
	Kind  int
	Count int64
}

type SweepResult struct {
	Deleted     int64
	WouldDelete int64
	Counts      []KindCount
	Malformed   int64 // has an expiration tag but no usable (positive) expiry; never swept
	Elapsed     time.Duration
}

type Sweeper struct {
	db  *sql.DB
	cfg Config
}

func New(db *sql.DB, cfg Config) *Sweeper {
	return &Sweeper{db: db, cfg: cfg}
}

const kindGiftWrap = 1059

// Sweep runs one pass: finds expired events and either logs (dry-run) or
// deletes them in batches. Kind 1059 events get an extended grace period
// so the keeper endpoint (P5b) can serve them to clients catching up on
// gaps in private thread history.
func (s *Sweeper) Sweep(ctx context.Context) (SweepResult, error) {
	start := time.Now()
	nowUnix := start.Unix()
	graceUnix := nowUnix - int64(s.cfg.GiftWrapGrace.Seconds())

	if s.cfg.DryRun {
		return s.dryRun(ctx, nowUnix, graceUnix, start)
	}
	return s.liveRun(ctx, nowUnix, graceUnix, start)
}

func (s *Sweeper) dryRun(ctx context.Context, nowUnix, graceUnix int64, start time.Time) (SweepResult, error) {
	var result SweepResult

	counts, malformed, err := s.countExpired(ctx, nowUnix, graceUnix)
	if err != nil {
		return result, fmt.Errorf("count expired events: %w", err)
	}

	result.Counts = counts
	result.Malformed = malformed
	result.Elapsed = time.Since(start)

	var total int64
	for _, kc := range counts {
		total += kc.Count
	}
	result.WouldDelete = total

	log.Printf("expiry-sweeper [dry-run]: %d expired events across %d kinds, %d with no usable expiry (took %v)",
		total, len(counts), malformed, result.Elapsed)
	for _, kc := range counts {
		label := "standard"
		if kc.Kind == kindGiftWrap {
			label = fmt.Sprintf("kind 1059 (grace %v)", s.cfg.GiftWrapGrace)
		}
		log.Printf("expiry-sweeper [dry-run]:   kind %d (%s): %d events", kc.Kind, label, kc.Count)
	}

	return result, nil
}

func (s *Sweeper) liveRun(ctx context.Context, nowUnix, graceUnix int64, start time.Time) (SweepResult, error) {
	var result SweepResult

	counts, malformed, err := s.countExpired(ctx, nowUnix, graceUnix)
	if err != nil {
		return result, fmt.Errorf("count expired events: %w", err)
	}
	result.Counts = counts
	result.Malformed = malformed

	var totalToDelete int64
	for _, kc := range counts {
		totalToDelete += kc.Count
	}

	log.Printf("expiry-sweeper: starting deletion of %d expired events (%d with no usable expiry skipped)", totalToDelete, malformed)

	var totalDeleted int64
	for ctx.Err() == nil {
		n, err := s.deleteBatch(ctx, nowUnix, graceUnix, s.cfg.BatchSize)
		if err != nil {
			result.Deleted = totalDeleted
			result.Elapsed = time.Since(start)
			return result, fmt.Errorf("delete batch after %d rows: %w", totalDeleted, err)
		}
		if n == 0 {
			break
		}
		totalDeleted += n

		if ctx.Err() != nil {
			break
		}

		select {
		case <-time.After(s.cfg.BatchPause):
		case <-ctx.Done():
		}
	}

	result.Deleted = totalDeleted
	result.Elapsed = time.Since(start)

	log.Printf("expiry-sweeper: deleted %d events (took %v)", totalDeleted, result.Elapsed)
	return result, nil
}

// expirationTestSQL evaluates cond against x.v, the expiry of event e as the
// relay reads it (handlers.GetExpiration): the first expiration tag whose value
// parses as an int64, whatever later tags say. NULL when there is none.
//
// Tag values are anyone's input, so no cast may fail: up to 18 digits always
// fit bigint. The rare rest (a sign, leading zeros, 19 digits) goes through
// numeric with the sign and zeros stripped and at most 19 digits left, and is
// dropped outside int64, as ParseInt does. OFFSET 0 keeps Postgres from
// repeating the parse for every use of x.v: without the plain-digits branch and
// that, this ran 15 times slower on 170k events.
func expirationTestSQL(cond string) string {
	return `(
	SELECT ` + cond + `
	FROM jsonb_array_elements(e.tags) WITH ORDINALITY AS a(t, n)
	CROSS JOIN LATERAL (
		SELECT CASE
			WHEN a.t->>1 ~ '^[0-9]{1,18}$' THEN (a.t->>1)::bigint
			WHEN a.t->>1 ~ '^[+-]?[0-9]+$' AND length(ltrim(a.t->>1, '+-0')) <= 19 THEN (
				SELECT CASE WHEN m.v BETWEEN -9223372036854775808 AND 9223372036854775807 THEN m.v::bigint END
				FROM (SELECT CASE WHEN left(a.t->>1, 1) = '-' THEN -1 ELSE 1 END
					* ('0' || ltrim(a.t->>1, '+-0'))::numeric AS v) m
			)
		END AS v
		OFFSET 0
	) x
	WHERE a.t->>0 = 'expiration' AND x.v IS NOT NULL
	ORDER BY a.n
	LIMIT 1
)`
}

// sweepableSQL is true for an event the relay already hides
// (handlers.IsExpired), and for kind 1059 only once the grace has passed too.
// $1 is now minus the grace, $2 is now. Deleting anything else would remove
// events readers can still see. The containment check is a cheap first pass.
var sweepableSQL = `e.tags @> '[["expiration"]]' AND ` +
	expirationTestSQL(`x.v > 0 AND x.v < CASE WHEN e.kind = 1059 THEN $1::bigint ELSE $2::bigint END`)

// countExpired returns per-kind counts of events eligible for deletion, plus
// the number of events whose expiration tags give no usable (positive) expiry.
func (s *Sweeper) countExpired(ctx context.Context, nowUnix, graceUnix int64) ([]KindCount, int64, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '30s'"); err != nil {
		return nil, 0, fmt.Errorf("set statement_timeout: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT e.kind, COUNT(*) AS cnt
		FROM event e
		WHERE `+sweepableSQL+`
		GROUP BY e.kind
		ORDER BY cnt DESC
	`, graceUnix, nowUnix)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	var counts []KindCount
	for rows.Next() {
		var kc KindCount
		if err := rows.Scan(&kc.Kind, &kc.Count); err != nil {
			return nil, 0, err
		}
		counts = append(counts, kc)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	var malformed int64
	err = tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM event e
		WHERE e.tags @> '[["expiration"]]'
		  AND EXISTS (SELECT 1 FROM jsonb_array_elements(e.tags) AS t WHERE t->>0 = 'expiration')
		  AND NOT COALESCE(`+expirationTestSQL(`x.v > 0`)+`, false)
	`).Scan(&malformed)
	if err != nil {
		return counts, 0, err
	}

	if err := tx.Commit(); err != nil {
		return counts, malformed, err
	}

	return counts, malformed, nil
}

// deleteBatch removes up to limit expired events in one statement. It skips
// events whose expiration tags give no usable expiry.
func (s *Sweeper) deleteBatch(ctx context.Context, nowUnix, graceUnix int64, limit int) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '30s'"); err != nil {
		return 0, fmt.Errorf("set statement_timeout: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
		DELETE FROM event
		WHERE id IN (
			SELECT e.id FROM event e
			WHERE `+sweepableSQL+`
			LIMIT $3
		)
	`, graceUnix, nowUnix, limit)
	if err != nil {
		return 0, err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// Start runs the sweep loop until ctx is cancelled. It logs each pass.
func (s *Sweeper) Start(ctx context.Context) {
	log.Printf("expiry-sweeper: started (dry_run=%v interval=%v batch=%d gift_wrap_grace=%v)",
		s.cfg.DryRun, s.cfg.Interval, s.cfg.BatchSize, s.cfg.GiftWrapGrace)

	if ctx.Err() == nil {
		if _, err := s.Sweep(ctx); err != nil {
			log.Printf("expiry-sweeper: initial sweep error: %v", err)
		}
	}

	ticker := time.NewTicker(s.cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if _, err := s.Sweep(ctx); err != nil {
				log.Printf("expiry-sweeper: error: %v", err)
			}
		case <-ctx.Done():
			log.Println("expiry-sweeper: stopped")
			return
		}
	}
}
