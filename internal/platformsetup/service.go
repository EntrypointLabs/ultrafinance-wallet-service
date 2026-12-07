// The platform setup service and the reserve flows. A reserve's address follows from its owners, threshold and
// deploy salt, so the row is stored with that address at once and a retried create finds it again. Creating
// returns what staff submit on chain; activating reads the multisig back and refuses unless its owners and
// threshold are exactly the stored ones. The service builds transactions but never signs for a reserve.

package platformsetup

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	sol "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/store"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/safe"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/pkg/squads"
)

// These are the chain families and custody kinds the setup routes handle.
const (
	familyEVM       = "evm"
	familySolana    = "solana"
	familyHyperCore = "hypercore"
	custodySafe     = "safe"
	custodySquads   = "squads"
	custodyPrivy    = "privy"
)

var (
	errNotReserve       = httperror.NotFound("reserve not found")
	errReserveMismatch  = httperror.Conflict("the multisig on chain does not have exactly the stored signers and threshold")
	errReserveTaken     = httperror.Conflict("this chain already has a reserve with a different address")
	errReserveNotActive = httperror.Conflict("the reserve on this chain is not active")
	errSignersFixed     = httperror.Conflict("signers can only change while the reserve is being provisioned")
	errNoChainReader    = httperror.Unprocessable("no chain reader is configured for this chain")
	errBadChainFamily   = httperror.Unprocessable("a reserve can only be created on an EVM chain or Solana")
	errNoApprover       = httperror.Unprocessable("no CCTP approver is configured, so a till that burns through CCTP cannot be activated")
)

// CCTPApprover gives an EVM till's USDC allowance to Circle's TokenMessenger once, inside the activating transaction.
type CCTPApprover interface {
	ApproveCCTP(ctx context.Context, tx bun.Tx, chain model.Chain, till model.PlatformWallet, usdc string) error
}

// Config holds the settings platform setup needs, the approver tills that burn through CCTP are activated with, whether the Solana till may call Circle's TokenMessengerMinter, which Privy can only allow wholesale, and the most lamports one Solana till transaction may top a customer up with.
type Config struct {
	Network             string
	SolanaTillCCTPBurns bool
	SolanaCustomerFloat uint64
	SquadsSecret        []byte
	Approver            CCTPApprover
}

// Service sets up and changes the wallets that belong to the platform.
type Service struct {
	db      *bun.DB
	cfg     Config
	repo    repository
	wallets Wallets
	intents IntentRecorder
	evm     map[string]EVMChain
	solana  SolanaChain
}

// New builds the service; db must connect as a member of uf_platform, and evm maps a chain id to its reader.
func New(db *bun.DB, cfg Config, wallets Wallets, intents IntentRecorder, evm map[string]EVMChain, solanaChain SolanaChain) *Service {
	return &Service{db: db, cfg: cfg, wallets: wallets, intents: intents, evm: evm, solana: solanaChain}
}

// Caller is the staff member making a change; where the request came from travels on the context.
type Caller struct {
	User model.PlatformUser
}

// actor returns who the audit trail names for this caller.
func (c Caller) actor() audit.Actor {
	return audit.Actor{Type: audit.ActorPlatformUser, ID: c.User.ID.String()}
}

// record writes one platform audit event for a change to a platform wallet resource.
func record(ctx context.Context, tx bun.IDB, c Caller, action, targetType string, targetID string, after any) error {
	return audit.Record(ctx, tx, audit.Platform(c.actor(), action, targetType, targetID).With(nil, after))
}

// locked runs fn in one transaction holding a Postgres advisory lock on name, so replicas take turns and the lock ends with the transaction.
func (s *Service) locked(ctx context.Context, name string, fn func(ctx context.Context, tx bun.Tx) error) error {
	return store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		if err := lock.AdvisoryXact(ctx, tx, "platformsetup:"+name); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// normalAddress checks an address for a chain family and returns it in the stored form.
func normalAddress(family, addr string) (string, error) {
	switch family {
	case familyEVM, familyHyperCore:
		if !common.IsHexAddress(addr) || !strings.HasPrefix(addr, "0x") {
			return "", httperror.BadRequest("invalid EVM address " + addr)
		}
		return strings.ToLower(addr), nil
	case familySolana:
		key, err := sol.PublicKeyFromBase58(addr)
		if err != nil {
			return "", httperror.BadRequest("invalid Solana address " + addr)
		}
		return key.String(), nil
	}
	return "", errBadChainFamily
}

// reservePlan is a reserve's predicted address and what staff submit to create it.
type reservePlan struct {
	custody string
	address string
	safe    *EVMCall
	squads  *SolanaProposal
}

// CreateReserve stores a reserve with its predicted address and proposed signers and returns how to create it.
func (s *Service) CreateReserve(ctx context.Context, c Caller, req CreateReserveRequest) (ReserveView, bool, error) {
	chain, err := s.repo.chain(ctx, s.db, req.ChainID)
	if err != nil {
		return ReserveView{}, false, err
	}
	if req.Threshold > len(req.Signers) {
		return ReserveView{}, false, httperror.BadRequest("threshold cannot be more than the number of signers")
	}
	owners := make([]string, 0, len(req.Signers))
	for _, sg := range req.Signers {
		addr, err := normalAddress(chain.Family, sg.Address)
		if err != nil {
			return ReserveView{}, false, err
		}
		if slices.Contains(owners, addr) {
			return ReserveView{}, false, httperror.BadRequest("each signer needs a different address")
		}
		owners = append(owners, addr)
	}
	plan, err := s.planReserve(ctx, chain, owners, req.Threshold, req.DeploySalt)
	if err != nil {
		return ReserveView{}, false, err
	}
	threshold := int16(req.Threshold)
	w := model.PlatformWallet{
		ID: store.NewID(), Role: roleReserve, ChainID: chain.ID, Custody: plan.custody, Label: req.Label,
		Address: &plan.address, Threshold: &threshold, DeploySalt: &req.DeploySalt, Status: statusProvisioning,
	}
	var created bool
	err = store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		created, err = s.repo.insertWallet(ctx, tx, &w)
		if err != nil {
			return err
		}
		if !created {
			existing, err := s.repo.liveReserve(ctx, tx, chain.ID)
			if err != nil {
				return err
			}
			if existing.Address == nil || *existing.Address != plan.address {
				return errReserveTaken
			}
			w = existing
			return nil
		}
		for i, sg := range req.Signers {
			row := model.PlatformWalletSigner{
				ID: store.NewID(), PlatformWalletID: w.ID, Label: sg.Label, SignerAddress: owners[i],
				Device: sg.Device, Status: statusProposed, ChangedBy: c.User.ID,
			}
			if _, err := s.repo.insertSigner(ctx, tx, &row); err != nil {
				return err
			}
		}
		return record(ctx, tx, c, "platform_wallet.reserve_created", "platform_wallet", w.ID.String(), walletView(w))
	})
	if err != nil {
		return ReserveView{}, false, err
	}
	view, err := s.reserveView(ctx, w)
	view.SafeDeploy, view.SquadsCreate = plan.safe, plan.squads
	return view, created, err
}

// planReserve works out a reserve's address on its chain and the transaction that creates it.
func (s *Service) planReserve(ctx context.Context, chain model.Chain, owners []string, threshold int, salt string) (reservePlan, error) {
	switch chain.Family {
	case familyEVM:
		return planSafe(chain, owners, threshold, salt)
	case familySolana:
		return s.planSquads(ctx, owners, threshold, salt)
	}
	return reservePlan{}, errBadChainFamily
}

// planSafe predicts a Safe's address and builds the factory call that deploys it.
func planSafe(chain model.Chain, owners []string, threshold int, salt string) (reservePlan, error) {
	d, err := safeDeployment(chain)
	if err != nil {
		return reservePlan{}, err
	}
	addrs := make([]common.Address, 0, len(owners))
	for _, o := range owners {
		addrs = append(addrs, common.HexToAddress(o))
	}
	plan, err := safe.PlanDeployment(d, addrs, uint64(threshold), salt)
	if err != nil {
		return reservePlan{}, httperror.BadRequest(err.Error())
	}
	return reservePlan{
		custody: custodySafe,
		address: strings.ToLower(plan.Address.Hex()),
		safe:    &EVMCall{To: strings.ToLower(plan.Factory.Hex()), Data: hexutil.Encode(plan.Calldata)},
	}, nil
}

// safeDeployment returns the Safe contracts of an EVM chain.
func safeDeployment(chain model.Chain) (safe.Deployment, error) {
	if chain.EVMChainID == nil {
		return safe.Deployment{}, errBadChainFamily
	}
	d, err := safe.DeploymentFor(big.NewInt(*chain.EVMChainID))
	if err != nil {
		return safe.Deployment{}, httperror.Unprocessable("no Safe deployment is known for this chain")
	}
	return d, nil
}

// squadsMembers turns signer addresses into multisig members who may propose, vote and execute.
func squadsMembers(owners []string) []squads.Member {
	members := make([]squads.Member, 0, len(owners))
	for _, o := range owners {
		members = append(members, squads.Member{Key: sol.MustPublicKeyFromBase58(o), Permissions: squads.PermAll})
	}
	return members
}

// squadsKeys derives a reserve's create key and multisig address from its deploy salt.
func (s *Service) squadsKeys(salt string) (sol.PrivateKey, sol.PublicKey, error) {
	createKey, err := squads.DeriveCreateKey(s.cfg.SquadsSecret, salt)
	if err != nil {
		return nil, sol.PublicKey{}, fmt.Errorf("squads create key: %w", err)
	}
	return createKey, squads.MultisigPDA(createKey.PublicKey()), nil
}

// planSquads predicts a Squads reserve's vault address and builds its create transaction, signed by the create key.
func (s *Service) planSquads(ctx context.Context, owners []string, threshold int, salt string) (reservePlan, error) {
	if s.solana == nil {
		return reservePlan{}, errNoChainReader
	}
	createKey, multisig, err := s.squadsKeys(salt)
	if err != nil {
		return reservePlan{}, err
	}
	treasury, err := squads.FetchTreasury(ctx, s.solana)
	if err != nil {
		return reservePlan{}, fmt.Errorf("squads treasury: %w", err)
	}
	creator := owners[0]
	ix, err := squads.NewMultisigCreateV2(squads.CreateMultisig{
		Treasury: treasury, CreateKey: createKey.PublicKey(), Creator: sol.MustPublicKeyFromBase58(creator),
		Threshold: uint16(threshold), Members: squadsMembers(owners), Memo: "UltraFinance reserve",
	})
	if err != nil {
		return reservePlan{}, httperror.BadRequest(err.Error())
	}
	tx, err := s.solanaTransaction(ctx, creator, []sol.Instruction{ix})
	if err != nil {
		return reservePlan{}, err
	}
	if _, err := tx.PartialSign(func(key sol.PublicKey) *sol.PrivateKey {
		if key.Equals(createKey.PublicKey()) {
			return &createKey
		}
		return nil
	}); err != nil {
		return reservePlan{}, fmt.Errorf("squads create: sign with create key: %w", err)
	}
	encoded, err := encodeTransaction(tx)
	if err != nil {
		return reservePlan{}, err
	}
	return reservePlan{
		custody: custodySquads,
		address: squads.VaultPDA(multisig, 0).String(),
		squads:  &SolanaProposal{Transaction: encoded, FeePayer: creator},
	}, nil
}

// solanaTransaction builds an unsigned Solana transaction on a fresh block hash.
func (s *Service) solanaTransaction(ctx context.Context, feePayer string, ixs []sol.Instruction) (*sol.Transaction, error) {
	bh, err := s.solana.LatestBlockhash(ctx)
	if err != nil {
		return nil, fmt.Errorf("solana block hash: %w", err)
	}
	return solana.BuildTransaction(feePayer, ixs, bh.Hash)
}

// encodeTransaction returns a Solana transaction in base64 wire form.
func encodeTransaction(tx *sol.Transaction) (string, error) {
	out, err := tx.ToBase64()
	if err != nil {
		return "", fmt.Errorf("encode solana transaction: %w", err)
	}
	return out, nil
}

// reserveView loads a reserve's live signers and builds its reply.
func (s *Service) reserveView(ctx context.Context, w model.PlatformWallet) (ReserveView, error) {
	signers, err := s.repo.liveSigners(ctx, s.db, w.ID)
	if err != nil {
		return ReserveView{}, err
	}
	return ReserveView{Wallet: walletView(w), Signers: signerViews(signers)}, nil
}

// Reserve returns one reserve and its signers.
func (s *Service) Reserve(ctx context.Context, id uuid.UUID) (ReserveView, error) {
	w, err := s.reserve(ctx, s.db, id, false)
	if err != nil {
		return ReserveView{}, err
	}
	return s.reserveView(ctx, w)
}

// reserve loads a platform wallet and refuses it unless it is a reserve.
func (s *Service) reserve(ctx context.Context, db bun.IDB, id uuid.UUID, lock bool) (model.PlatformWallet, error) {
	w, err := s.repo.wallet(ctx, db, id, lock)
	if errors.Is(err, store.ErrNotFound) || (err == nil && w.Role != roleReserve) {
		return model.PlatformWallet{}, errNotReserve
	}
	return w, err
}

// ActivateReserve reads a reserve back from the chain and makes it active when it holds exactly the stored signers.
func (s *Service) ActivateReserve(ctx context.Context, c Caller, id uuid.UUID) (ReserveView, error) {
	w, err := s.reserve(ctx, s.db, id, false)
	if err != nil {
		return ReserveView{}, err
	}
	if w.Status != statusProvisioning {
		return s.reserveView(ctx, w)
	}
	signers, err := s.repo.liveSigners(ctx, s.db, w.ID)
	if err != nil {
		return ReserveView{}, err
	}
	owners := make([]string, 0, len(signers))
	for _, sg := range signers {
		owners = append(owners, sg.SignerAddress)
	}
	if err := s.checkReserveOnChain(ctx, w, owners); err != nil {
		return ReserveView{}, err
	}
	err = store.InTx(ctx, s.db, func(ctx context.Context, tx bun.Tx) error {
		w, err = s.reserve(ctx, tx, w.ID, true)
		if err != nil || w.Status != statusProvisioning {
			return err
		}
		now := store.Now()
		if err := s.repo.activateWallet(ctx, tx, w.ID, now); err != nil {
			return err
		}
		if err := s.repo.activateSigners(ctx, tx, w.ID, now); err != nil {
			return err
		}
		w, err = s.repo.wallet(ctx, tx, w.ID, false)
		if err != nil {
			return err
		}
		return record(ctx, tx, c, "platform_wallet.reserve_activated", "platform_wallet", w.ID.String(), walletView(w))
	})
	if err != nil {
		return ReserveView{}, err
	}
	return s.reserveView(ctx, w)
}

// safeReader returns a Safe reader for an EVM chain.
func (s *Service) safeReader(ctx context.Context, chainID string) (*safe.Reader, error) {
	caller, ok := s.evm[chainID]
	if !ok {
		return nil, errNoChainReader
	}
	chain, err := s.repo.chain(ctx, s.db, chainID)
	if err != nil {
		return nil, err
	}
	d, err := safeDeployment(chain)
	if err != nil {
		return nil, err
	}
	return safe.NewReader(caller, d), nil
}
