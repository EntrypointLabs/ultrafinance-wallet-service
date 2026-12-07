// Runs the housekeeping jobs with several replicas at once: checkpoints are written once per pass, chain onto each
// other, match an independent recomputation and are anchored once, in memory and in a fake locked S3 bucket, and the
// verifier catches a changed anchor or row, for the ledger and the signature record alike; a period is opened
// idempotently, closed in two steps exactly once each, refuses postings dated inside it, and gets one snapshot per
// account with the right balance.

package housekeeping

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/filestore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/ledger"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/testdb"
)

// replicas is how many copies of each job run at once in these tests.
const replicas = 4

// memoryStore is a write-once store in memory that refuses to change a digest it already holds.
type memoryStore struct {
	mu   sync.Mutex
	puts map[string][]byte
}

// Put keeps the digest under key, returning the same reference when the same digest is put again.
func (m *memoryStore) Put(_ context.Context, key string, digest []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.puts[key]; ok && string(old) != string(digest) {
		return "", os.ErrExist
	}
	m.puts[key] = digest
	return "mem://" + key, nil
}

// Get returns the digest kept under key.
func (m *memoryStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.puts[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return d, nil
}

// fakeS3 is a locked S3 bucket in memory that refuses to overwrite a key written with If-None-Match and keeps one version per key.
type fakeS3 struct {
	mu       sync.Mutex
	objects  map[string][]byte
	versions map[string]string
	puts     int
}

// ServeHTTP answers the bucket checks, version listings, conditional writes and reads the anchor store makes.
func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.TrimPrefix(r.URL.Path, "/anchors/")
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Has("versioning"):
		fmt.Fprint(w, `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`)
	case r.Method == http.MethodGet && r.URL.Query().Has("object-lock"):
		fmt.Fprint(w, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>COMPLIANCE</Mode><Years>10</Years></DefaultRetention></Rule></ObjectLockConfiguration>`)
	case r.Method == http.MethodGet && r.URL.Query().Has("versions"):
		fmt.Fprint(w, `<ListVersionsResult><Name>anchors</Name><IsTruncated>false</IsTruncated>`)
		for k, id := range f.versions {
			if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
				fmt.Fprintf(w, `<Version><Key>%s</Key><VersionId>%s</VersionId><IsLatest>true</IsLatest></Version>`, k, id)
			}
		}
		fmt.Fprint(w, `</ListVersionsResult>`)
	case r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		if _, ok := f.objects[key]; ok {
			w.WriteHeader(http.StatusPreconditionFailed)
			fmt.Fprint(w, `<Error><Code>PreconditionFailed</Code></Error>`)
			return
		}
		f.puts++
		f.objects[key] = body
		f.versions[key] = fmt.Sprintf("v%d", f.puts)
		w.Header().Set("x-amz-version-id", f.versions[key])
	case r.Method == http.MethodGet:
		body, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `<Error><Code>NoSuchKey</Code></Error>`)
			return
		}
		w.Header().Set("x-amz-version-id", f.versions[key])
		_, _ = w.Write(body)
	}
}

// together runs fn in replicas goroutines at once and waits for all of them.
func together(fn func()) {
	var wg sync.WaitGroup
	for range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}
	wg.Wait()
}

// auditCount returns how many audit events with the given action exist.
func auditCount(t *testing.T, d testdb.DB, action string) int64 {
	t.Helper()
	n, err := d.Admin.NewSelect().Table("audit_event").Where("action = ?", action).Count(context.Background())
	require.NoError(t, err)
	return n
}

// TestCheckpoints checks concurrent passes write one chained, verifiable, anchored checkpoint each time.
func TestCheckpoints(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	assets := testdb.Seed(t, d.Admin)
	recon := d.Reconciler.DB
	app := testdb.App(t, d.Admin)
	testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(1_000_000))
	testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(2_000_000))
	mem := &memoryStore{puts: map[string][]byte{}}

	together(func() {
		_, err := NewCheckpointer(recon, mem).Run(ctx)
		require.NoError(t, err)
	})
	var cps []model.LedgerCheckpoint
	require.NoError(t, d.Admin.NewSelect().Model(&cps).OrderExpr("to_seq").Scan(ctx))
	require.Len(t, cps, 1)
	first := cps[0]
	rows, err := readRows(ctx, d.Admin, 0, first.ToSeq, 1000)
	require.NoError(t, err)
	require.Len(t, rows, 4)
	require.Equal(t, int64(4), first.EntryCount)
	require.Equal(t, Digest(nil, rows), first.Digest)
	require.NotNil(t, first.AnchoredAt)
	require.Equal(t, "mem://"+AnchorKey(first.ToSeq), *first.AnchorRef)

	testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(3_000_000))
	together(func() {
		_, err := NewCheckpointer(recon, mem).Run(ctx)
		require.NoError(t, err)
	})
	cps = nil
	require.NoError(t, d.Admin.NewSelect().Model(&cps).OrderExpr("to_seq").Scan(ctx))
	require.Len(t, cps, 2)
	second := cps[1]
	require.Equal(t, first.ToSeq+1, second.FromSeq)
	require.Equal(t, first.Digest, second.PrevDigest)
	rows, err = readRows(ctx, d.Admin, first.ToSeq, second.ToSeq, 1000)
	require.NoError(t, err)
	require.Equal(t, Digest(first.Digest, rows), second.Digest)
	require.Len(t, mem.puts, 2)

	testdb.LedgerBalanced(t, d)
}

// TestS3Anchoring checks replicas anchor each checkpoint in S3 once, the verifier passes, and a changed anchor
// or ledger entry is caught.
func TestS3Anchoring(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	assets := testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(1_000_000))
	fake := &fakeS3{objects: map[string][]byte{}, versions: map[string]string{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	newStore := func() *filestore.S3Anchor {
		s, err := filestore.NewS3Anchor(ctx, filestore.AnchorConfig{
			Bucket: "anchors", Region: "us-east-1", Endpoint: srv.URL, AccessKeyID: "k", SecretAccessKey: "s",
			KeyPrefix: "ledger", KMSKeyID: "kms", RetentionYears: 10, UsePathStyle: true,
		})
		require.NoError(t, err)
		require.NoError(t, s.Verify(ctx))
		return s
	}

	together(func() {
		_, err := NewCheckpointer(d.Reconciler.DB, newStore()).Run(ctx)
		require.NoError(t, err)
	})
	testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(2_000_000))
	together(func() {
		_, err := NewCheckpointer(d.Reconciler.DB, newStore()).Run(ctx)
		require.NoError(t, err)
	})
	require.Equal(t, 2, fake.puts)
	res, err := Verify(ctx, d.Reconciler.DB, newStore())
	require.NoError(t, err)
	require.Equal(t, VerifyResult{Checked: 2, Anchored: 2}, res)

	var first model.LedgerCheckpoint
	require.NoError(t, d.Admin.NewSelect().Model(&first).OrderExpr("to_seq").Limit(1).Scan(ctx))
	key := "ledger/" + AnchorKey(first.ToSeq)
	fake.mu.Lock()
	kept := fake.objects[key]
	fake.objects[key] = []byte(strings.Repeat("ab", 32))
	fake.mu.Unlock()
	_, err = Verify(ctx, d.Reconciler.DB, newStore())
	require.ErrorIs(t, err, ErrChainBroken)
	_, err = newStore().Put(ctx, AnchorKey(first.ToSeq), first.Digest)
	require.ErrorIs(t, err, filestore.ErrAnchorMismatch)
	fake.mu.Lock()
	fake.objects[key] = kept
	fake.mu.Unlock()

	tx, err := d.Admin.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "set local session_replication_role = replica")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "update ledger_entry set amount = amount + 1 where seq = ?", first.ToSeq)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	_, err = Verify(ctx, d.Reconciler.DB, newStore())
	require.ErrorIs(t, err, ErrChainBroken)
}

// signatureRecord writes one signed record for a fresh request as the runtime role.
func signatureRecord(t *testing.T, d testdb.DB, app model.App) {
	t.Helper()
	hash := make([]byte, 32)
	copy(hash, uuid.New().NodeID())
	copy(hash[16:], []byte(uuid.NewString()))
	wallet, sig := "0x"+uuid.NewString(), "0xsig"
	rec := model.SignatureRecord{
		AttemptID: uuid.New(), AppID: &app.AppID, WalletAddress: &wallet, WalletKind: "deposit", Purpose: "transfer",
		Outcome: "signed", RequestHash: hash, Summary: []byte(`{"amount":"1"}`), Signature: &sig, Caller: "system",
	}
	_, err := d.App.NewInsert().Model(&rec).ExcludeColumn("seq", "id", "occurred_at").Exec(context.Background())
	require.NoError(t, err)
}

// TestSignatureCheckpoints checks the signature record is checkpointed and anchored once by many replicas, chains
// across passes, verifies, and that a changed row or anchor is caught.
func TestSignatureCheckpoints(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	testdb.Seed(t, d.Admin)
	app := testdb.App(t, d.Admin)
	mem := &memoryStore{puts: map[string][]byte{}}
	for range 3 {
		signatureRecord(t, d, app)
	}
	together(func() {
		_, err := NewCheckpointer(d.Reconciler.DB, mem).Run(ctx)
		require.NoError(t, err)
	})
	signatureRecord(t, d, app)
	together(func() {
		_, err := NewCheckpointer(d.Reconciler.DB, mem).Run(ctx)
		require.NoError(t, err)
	})
	var cps []model.LedgerCheckpoint
	require.NoError(t, d.Admin.NewSelect().Model(&cps).ModelTableExpr("signature_checkpoint AS ledger_checkpoint").OrderExpr("to_seq").Scan(ctx))
	require.Len(t, cps, 2)
	require.Equal(t, cps[0].Digest, cps[1].PrevDigest)
	require.EqualValues(t, 3, cps[0].EntryCount)
	require.Contains(t, mem.puts, SignatureAnchorKey(cps[1].ToSeq))
	res, err := VerifySignatures(ctx, d.Reconciler.DB, mem)
	require.NoError(t, err)
	require.Equal(t, VerifyResult{Checked: 2, Anchored: 2}, res)

	key := SignatureAnchorKey(cps[0].ToSeq)
	kept := mem.puts[key]
	mem.puts[key] = []byte(strings.Repeat("ab", 32))
	_, err = VerifySignatures(ctx, d.Reconciler.DB, mem)
	require.ErrorIs(t, err, ErrChainBroken)
	mem.puts[key] = kept

	tx, err := d.Admin.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "set local session_replication_role = replica")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "update signature_record set summary = '{\"amount\":\"2\"}' where seq = ?", cps[0].ToSeq)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	_, err = VerifySignatures(ctx, d.Reconciler.DB, mem)
	require.ErrorIs(t, err, ErrChainBroken)
	_, err = Verify(ctx, d.Reconciler.DB, mem)
	require.NoError(t, err, "the ledger chain is untouched")
}

// TestPeriodClose checks opening is idempotent and concurrent closes take each step once, with correct snapshots.
func TestPeriodClose(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	assets := testdb.Seed(t, d.Admin)
	recon := d.Reconciler.DB
	app := testdb.App(t, d.Admin)
	treasury := testdb.FundTreasury(t, d, app, assets.USDCBase, model.NewAmount(5_000_000))
	staff := testdb.PlatformUser(t, d.Admin, "admin")
	actor := audit.Actor{Type: audit.ActorPlatformUser, ID: staff.ID.String()}
	periods := NewPeriods(d.Platform)

	starts := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)
	ends := time.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	period, created, err := periods.Open(ctx, actor, starts, ends)
	require.NoError(t, err)
	require.True(t, created)
	again, created, err := periods.Open(ctx, actor, starts, ends)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, period.ID, again.ID)
	_, _, err = periods.Open(ctx, actor, starts, ends.Add(time.Hour))
	require.ErrorIs(t, err, ErrPeriodMismatch)

	together(func() {
		_, err := periods.Close(ctx, actor, staff.ID, period.ID)
		require.NoError(t, err)
	})
	require.Equal(t, int64(1), auditCount(t, d, "ledger.period_closing"))
	require.Zero(t, auditCount(t, d, "ledger.period_closed"))

	equity, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(t, err)
	holding, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountInTransit, Unit: "USDC", AssetID: &assets.USDCBase, TransitRoute: ledger.Ptr(ledger.TransitFiat)})
	require.NoError(t, err)
	_, err = ledger.Post(ctx, d.Platform, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: uuid.NewString(), ReasonCode: "late",
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(1)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(1)},
		},
	})
	require.ErrorIs(t, err, ledger.ErrRefused)

	together(func() {
		_, err := NewSnapshotter(recon).Run(ctx)
		require.NoError(t, err)
	})
	var snapshot model.AccountBalanceSnapshot
	require.NoError(t, d.Admin.NewSelect().Model(&snapshot).Where("accounting_period_id = ? AND ledger_account_id = ?", period.ID, treasury.ID).Scan(ctx))
	require.Equal(t, "5000000", snapshot.Balance.String())

	together(func() {
		_, err := periods.Close(ctx, actor, staff.ID, period.ID)
		require.NoError(t, err)
	})
	var closed model.AccountingPeriod
	require.NoError(t, d.Admin.NewSelect().Model(&closed).Where("id = ?", period.ID).Scan(ctx))
	require.Equal(t, PeriodClosed, closed.Status)
	require.Equal(t, int64(1), auditCount(t, d, "ledger.period_closed"))

	testdb.LedgerBalanced(t, d)
}

// TestSnapshotWaitsForPostUnderWay starts a post dated in an open period, closes the period before the post commits,
// and expects the snapshot to wait for the post and count it.
func TestSnapshotWaitsForPostUnderWay(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	assets := testdb.Seed(t, d.Admin)
	staff := testdb.PlatformUser(t, d.Admin, "admin")
	actor := audit.Actor{Type: audit.ActorPlatformUser, ID: staff.ID.String()}
	periods := NewPeriods(d.Platform)
	period, _, err := periods.Open(ctx, actor, time.Now().Add(-time.Hour).UTC(), time.Now().Add(time.Hour).UTC())
	require.NoError(t, err)
	equity, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountPlatformEquity, Unit: "USDC"})
	require.NoError(t, err)
	till := model.PlatformWallet{
		Role: "till", ChainID: testdb.ChainBase, Custody: "privy", Label: "till", Address: ledger.Ptr("0x00000000000000000000000000000000000000c1"),
		PrivyWalletID: ledger.Ptr("privy-till"), Status: "active", ActivatedAt: ledger.Ptr(time.Now()),
	}
	_, err = d.Admin.NewInsert().Model(&till).Returning("*").Exec(ctx)
	require.NoError(t, err)
	holding, err := ledger.EnsureAccount(ctx, d.Platform, ledger.AccountKey{Kind: ledger.AccountWalletHolding, Unit: "USDC", AssetID: &assets.USDCBase, PlatformWalletID: &till.ID})
	require.NoError(t, err)

	tx, err := d.Platform.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = ledger.Post(ctx, tx, ledger.PostRequest{
		Kind: ledger.KindEquityContribution, IdempotencyKey: uuid.NewString(), ReasonCode: "in flight",
		Entries: []ledger.Entry{
			{AccountID: holding.ID, Direction: ledger.Debit, Amount: model.NewAmount(7)},
			{AccountID: equity.ID, Direction: ledger.Credit, Amount: model.NewAmount(7)},
		},
	})
	require.NoError(t, err)
	_, err = periods.Close(ctx, actor, staff.ID, period.ID)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := NewSnapshotter(d.Reconciler.DB).Run(ctx)
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
		t.Fatal("the snapshot ran while a post dated in the period was still under way")
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, tx.Commit())
	require.NoError(t, <-done)

	var snapshot model.AccountBalanceSnapshot
	require.NoError(t, d.Admin.NewSelect().Model(&snapshot).Where("accounting_period_id = ? AND ledger_account_id = ?", period.ID, holding.ID).Scan(ctx))
	require.Equal(t, "7", snapshot.Balance.String())
	testdb.LedgerBalanced(t, d)
}
