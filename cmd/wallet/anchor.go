// Ledger checkpoint anchoring. With ANCHOR_S3_BUCKET set, checkpoint digests go to a locked S3 bucket that is checked
// at startup, and startup is refused if the bucket is not versioned with COMPLIANCE-mode object lock. Without it the
// refusing stand-in keeps checkpoints unanchored, and that is logged once an hour. "verify-checkpoints" recomputes
// the chain from the database it is pointed at, ideally a replica, and compares every anchored digest with S3.

package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/filestore"
	"github.com/EntrypointLabs/ultrafinance-kit/postgres"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/config"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/housekeeping"
)

// These name the verifier command and how often the "not anchored" warning may repeat.
const (
	verifyCommand        = "verify-checkpoints"
	unanchoredLogEvery   = time.Hour
	anchorVerifyDeadline = 30 * time.Second
)

// newS3Anchor builds the locked S3 store from the anchor settings and checks the bucket is safe to anchor in.
func newS3Anchor(ctx context.Context, cfg config.Anchor) (*filestore.S3Anchor, error) {
	store, err := filestore.NewS3Anchor(ctx, filestore.AnchorConfig{
		Bucket: cfg.Bucket, Region: cfg.Region, Endpoint: cfg.Endpoint, AccessKeyID: cfg.AccessKeyID,
		SecretAccessKey: cfg.SecretAccessKey, KeyPrefix: cfg.Prefix, KMSKeyID: cfg.KMSKeyID,
		RetentionYears: cfg.RetentionYears, UsePathStyle: cfg.UsePathStyle,
	})
	if err != nil {
		return nil, fmt.Errorf("anchor: %w", err)
	}
	vctx, cancel := context.WithTimeout(ctx, anchorVerifyDeadline)
	defer cancel()
	if err := store.Verify(vctx); err != nil {
		return nil, fmt.Errorf("anchor: bucket %s: %w", cfg.Bucket, err)
	}
	return store, nil
}

// anchorStore returns the locked S3 store when a bucket is configured, or the refusing stand-in when none is.
func anchorStore(ctx context.Context, cfg config.Anchor, log *zap.Logger) (housekeeping.WriteOnceStore, error) {
	if !cfg.Enabled() {
		log.Warn("ANCHOR_S3_BUCKET is not set; ledger checkpoints are written but not anchored")
		return housekeeping.NotConfiguredStore{}, nil
	}
	return newS3Anchor(ctx, cfg)
}

// housekeepingErrors logs every housekeeping failure, except that "no store configured" is logged at most once an hour.
func housekeepingErrors(log *zap.Logger) func(error) {
	var mu sync.Mutex
	var last time.Time
	return func(err error) {
		if errors.Is(err, housekeeping.ErrStoreNotConfigured) {
			mu.Lock()
			defer mu.Unlock()
			if time.Since(last) < unanchoredLogEvery {
				return
			}
			last = time.Now()
			log.Warn("ledger checkpoints are not anchored", zap.Error(err))
			return
		}
		log.Error("housekeeping round failed", zap.Error(err))
	}
}

// verifyCheckpoints recomputes every ledger and signature record checkpoint as uf_reconciler and compares each
// anchored digest with the copy in S3; it fails on the first difference.
func verifyCheckpoints(ctx context.Context, cfg config.Config, opts []postgres.Option, log *zap.Logger) (err error) {
	if !cfg.Anchor.Enabled() {
		return errors.New("verify-checkpoints needs ANCHOR_S3_BUCKET")
	}
	store, err := newS3Anchor(ctx, cfg.Anchor)
	if err != nil {
		return err
	}
	recon := cfg.Postgres.As(cfg.Roles.ReconcilerUser, cfg.Roles.ReconcilerPassword)
	db, err := postgres.New(ctx, recon.Kit(cfg.Server.ServiceName+"-verifier"), opts...)
	if err != nil {
		return fmt.Errorf("postgres: verifier pool: %w", err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	for _, v := range []struct {
		name   string
		verify func(context.Context, bun.IDB, housekeeping.DigestReader) (housekeeping.VerifyResult, error)
	}{{"ledger", housekeeping.Verify}, {"signature record", housekeeping.VerifySignatures}} {
		res, err := v.verify(ctx, db.DB, store)
		if err != nil {
			return err
		}
		log.Info(v.name+" checkpoints verified",
			zap.Int("checked", res.Checked), zap.Int("anchored", res.Anchored), zap.Int("unanchored", res.Unanchored))
	}
	return nil
}
