package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

type referralSeedStubState struct {
	mu          sync.Mutex
	seeded      bool
	insertErr   error
	selectCalls int
	seedCalls   int
}

type referralSeedDriver struct {
	state *referralSeedStubState
}

func (d *referralSeedDriver) Open(_ string) (driver.Conn, error) {
	return &referralSeedConn{state: d.state}, nil
}

type referralSeedConn struct {
	state *referralSeedStubState
}

func (c *referralSeedConn) Prepare(_ string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *referralSeedConn) Close() error                          { return nil }
func (c *referralSeedConn) Begin() (driver.Tx, error)             { return &referralSeedTx{}, nil }
func (c *referralSeedConn) BeginTx(_ context.Context, _ driver.TxOptions) (driver.Tx, error) {
	return &referralSeedTx{}, nil
}

func (c *referralSeedConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if strings.Contains(query, "INSERT INTO public.referral_campaign_revisions") {
		c.state.mu.Lock()
		defer c.state.mu.Unlock()
		c.state.seedCalls++
		if c.state.insertErr != nil {
			return nil, c.state.insertErr
		}
		c.state.seeded = true
		return driver.RowsAffected(1), nil
	}
	return driver.RowsAffected(0), nil
}

func (c *referralSeedConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM public.referral_campaign_revisions") {
		c.state.mu.Lock()
		defer c.state.mu.Unlock()
		c.state.selectCalls++
		if !c.state.seeded {
			return &referralSeedRows{done: true}, nil
		}
		return &referralSeedRows{seed: defaultReferralCampaign()}, nil
	}
	return &referralSeedRows{done: true}, nil
}

type referralSeedTx struct{}

func (t *referralSeedTx) Commit() error   { return nil }
func (t *referralSeedTx) Rollback() error { return nil }

type referralSeedRows struct {
	seed ReferralCampaign
	done bool
}

func (r *referralSeedRows) Columns() []string {
	return []string{"revision", "enabled", "starts_at", "ends_at", "effective_at", "actor_uuid", "reason"}
}
func (r *referralSeedRows) Close() error { return nil }
func (r *referralSeedRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.seed.Revision
	dest[1] = r.seed.Enabled
	dest[2] = *r.seed.StartsAt
	dest[3] = *r.seed.EndsAt
	dest[4] = r.seed.EffectiveAt
	dest[5] = nil
	dest[6] = r.seed.Reason
	return nil
}

var registerReferralSeedDriverOnce sync.Once

func openReferralSeedStubDB(t *testing.T, state *referralSeedStubState) *sql.DB {
	t.Helper()
	name := "referral-seed-stub-" + t.Name()
	sql.Register(name, &referralSeedDriver{state: state})
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatalf("open stub db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestPostgresGetReferralCampaignSeedsEmptyTableIdempotently(t *testing.T) {
	state := &referralSeedStubState{}
	st := &postgresStore{db: openReferralSeedStubDB(t, state)}

	campaign, err := st.GetReferralCampaign(context.Background(), time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("expected auto-seeded campaign, got err=%v", err)
	}
	if campaign == nil || !campaign.Enabled || campaign.Revision != 1 || campaign.Reason != "initial XConnect campaign defaults" {
		t.Fatalf("unexpected seeded campaign: %+v", campaign)
	}
	if state.seedCalls != 1 || state.selectCalls != 2 {
		t.Fatalf("expected 1 seed and 2 selects, got seed=%d select=%d", state.seedCalls, state.selectCalls)
	}

	// Subsequent read hits directly without re-seeding.
	if _, err := st.GetReferralCampaign(context.Background(), time.Date(2026, 12, 3, 6, 1, 0, 0, time.UTC)); err != nil {
		t.Fatalf("subsequent read failed: %v", err)
	}
	if state.seedCalls != 1 || state.selectCalls != 3 {
		t.Fatalf("expected no extra seed on subsequent read, got seed=%d select=%d", state.seedCalls, state.selectCalls)
	}
}

func TestPostgresGetReferralCampaignSurfacesSeedError(t *testing.T) {
	state := &referralSeedStubState{insertErr: errors.New("permission denied for table referral_campaign_revisions")}
	st := &postgresStore{db: openReferralSeedStubDB(t, state)}

	if _, err := st.GetReferralCampaign(context.Background(), time.Now().UTC()); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected permission denied seed error, got %v", err)
	}
}
