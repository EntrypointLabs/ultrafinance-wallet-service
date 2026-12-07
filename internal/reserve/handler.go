// Staff routes under /admin/v1/reserve-proposals: list and read proposals, prepare one, add a Safe signer's
// signature, record the Safe execution and, admins only, abandon a stuck one. Reading a proposal gives signers what
// they sign: the SafeTx and hash with the execTransaction calldata once enough have signed, or the Squads votes.
// Every write is repeat-safe by status, so a retried request changes nothing.

package reserve

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	sol "github.com/gagliardetto/solana-go"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-wallet-service/internal/model"
)

// idParam is the URL parameter holding a proposal id.
const idParam = "id"

// prepareRequest names the Squads member who will create the vault transaction; Safe proposals need nothing.
type prepareRequest struct {
	Proposer string `json:"proposer" binding:"max=64"`
}

// signatureRequest is one Safe signer's signature over the SafeTx hash.
type signatureRequest struct {
	Signer    string `json:"signer" binding:"required,max=64"`
	Signature string `json:"signature" binding:"required,max=200"`
}

// executionRequest is the transaction that executed a Safe proposal.
type executionRequest struct {
	TxHash string `json:"tx_hash" binding:"required,len=66,startswith=0x"`
}

// summaryView is one proposal in a list.
type summaryView struct {
	ID               uuid.UUID  `json:"id"`
	MovementID       *uuid.UUID `json:"movement_id,omitempty"`
	Purpose          string     `json:"purpose"`
	ReferenceID      *uuid.UUID `json:"reference_id,omitempty"`
	PlatformWalletID uuid.UUID  `json:"platform_wallet_id"`
	ChainID          string     `json:"chain_id"`
	Status           string     `json:"status"`
	FailureReason    *string    `json:"failure_reason,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// safeView is the SafeTx signers sign, its hash, and the calldata to send once enough have signed.
type safeView struct {
	Safe            string  `json:"safe"`
	To              string  `json:"to"`
	Value           string  `json:"value"`
	Data            string  `json:"data"`
	Operation       int     `json:"operation"`
	Nonce           string  `json:"nonce"`
	SafeTxHash      string  `json:"safe_tx_hash"`
	Threshold       int16   `json:"threshold"`
	ExecutionTxHash *string `json:"execution_tx_hash,omitempty"`
	ExecData        string  `json:"exec_data,omitempty"`
}

// accountView is one account of an instruction.
type accountView struct {
	PublicKey string `json:"pubkey"`
	Signer    bool   `json:"is_signer"`
	Writable  bool   `json:"is_writable"`
}

// instructionView is one Solana instruction for the proposer to sign.
type instructionView struct {
	ProgramID string        `json:"program_id"`
	Accounts  []accountView `json:"accounts"`
	Data      string        `json:"data"`
}

// squadsView is the transaction at its index, and the instructions a named member signs: creating a prepared vault
// transaction, or for an abandoned one the reject and cancel votes, of which Squads accepts the one that fits.
type squadsView struct {
	Index        int64             `json:"index"`
	VaultMessage string            `json:"vault_message,omitempty"`
	Instructions []instructionView `json:"instructions,omitempty"`
}

// proposalView is one proposal with what it pays and what signers need.
type proposalView struct {
	summaryView
	PayoutID    *uuid.UUID  `json:"payout_id,omitempty"`
	AssetID     int         `json:"asset_id"`
	Amount      string      `json:"amount"`
	Destination string      `json:"destination"`
	Approvals   []string    `json:"approvals"`
	Safe        *safeView   `json:"safe,omitempty"`
	Squads      *squadsView `json:"squads,omitempty"`
}

// handler serves the reserve proposal routes.
type handler struct {
	d   httpapi.Deps
	svc *Service
}

// Module returns the reserve proposal routes for httpapi.Register.
func Module(svc *Service) httpapi.Module {
	return func(d httpapi.Deps, r httpapi.Routes) {
		h := handler{d: d, svc: svc}
		admin := httpapi.RequireStaff(d, httpapi.StaffAdmin)
		anyStaff := httpapi.RequireStaff(d)
		strict := r.Admin.Group("", d.Strict(httpapi.LimitStaffSign)...)
		r.Admin.GET("/reserve-proposals", anyStaff, h.list)
		r.Admin.GET("/reserve-proposals/:id", anyStaff, h.get)
		strict.POST("/reserve-proposals/:id/prepare", admin, h.prepare)
		strict.POST("/reserve-proposals/:id/signatures", admin, h.sign)
		strict.POST("/reserve-proposals/:id/execution", admin, h.execution)
		strict.POST("/reserve-proposals/:id/abandon", admin, h.abandon)
	}
}

// staff returns the calling staff member and the audit actor for them.
func staff(c *gin.Context) (uuid.UUID, audit.Actor, error) {
	user, ok := httpapi.StaffFrom(c)
	if !ok {
		return uuid.Nil, audit.Actor{}, auth.ErrForbidden
	}
	return user.ID, audit.Actor{Type: audit.ActorPlatformUser, ID: user.ID.String()}, nil
}

// list handles GET /admin/v1/reserve-proposals, newest first, optionally by status.
// @Summary List reserve proposals
// @Description Reserve transactions waiting for or done by the 2-of-3 signers, newest first.
// @Tags reserve
// @Produce json
// @Security StaffAuth
// @Param status query string false "Only proposals with this status"
// @Param limit query int false "Page size, 1 to 200"
// @Param after query string false "The next value of the previous page"
// @Success 200 {object} httpapi.List[summaryView]
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/reserve-proposals [get]
func (h handler) list(c *gin.Context) {
	page, err := httpapi.PageOf(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	rows, err := h.svc.List(c.Request.Context(), c.Query("status"), page)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	id := func(p model.ReserveProposal) uuid.UUID { return p.ID }
	c.JSON(http.StatusOK, httpapi.NewList(rows, page, id, summary))
}

// get handles GET /admin/v1/reserve-proposals/:id; ?proposer= adds the Squads instructions for that member.
// @Summary Get a reserve proposal
// @Description What signers sign: the SafeTx and hash, with the execTransaction calldata once enough have signed, or the Squads instructions for the named member.
// @Tags reserve
// @Produce json
// @Security StaffAuth
// @Param id path string true "Reserve proposal id"
// @Param proposer query string false "Squads member to build instructions for"
// @Success 200 {object} proposalView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/reserve-proposals/{id} [get]
func (h handler) get(c *gin.Context) {
	id, err := httpapi.ParamID(c, idParam)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	plan, err := h.svc.Get(c.Request.Context(), id)
	h.reply(c, plan, c.Query("proposer"), err)
}

// prepare handles POST /admin/v1/reserve-proposals/:id/prepare.
// @Summary Prepare a reserve proposal
// @Description Builds the Safe transaction at the next nonce, or the Squads vault transaction at the next index. Admin only.
// @Tags reserve
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param id path string true "Reserve proposal id"
// @Param body body prepareRequest true "Squads proposer, if any"
// @Success 200 {object} proposalView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/reserve-proposals/{id}/prepare [post]
func (h handler) prepare(c *gin.Context) {
	who, actor, err := staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	id, err := httpapi.ParamID(c, idParam)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var in prepareRequest
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return
	}
	plan, err := h.svc.Prepare(c.Request.Context(), actor, who, id, in.Proposer)
	h.reply(c, plan, in.Proposer, err)
}

// sign handles POST /admin/v1/reserve-proposals/:id/signatures.
// @Summary Add a Safe signature
// @Description Adds one signer's checked signature over the SafeTx hash. Admin only.
// @Tags reserve
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param id path string true "Reserve proposal id"
// @Param body body signatureRequest true "Signer and signature"
// @Success 200 {object} proposalView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 422 {object} httperror.Response "Not allowed in the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/reserve-proposals/{id}/signatures [post]
func (h handler) sign(c *gin.Context) {
	_, actor, err := staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	id, err := httpapi.ParamID(c, idParam)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var in signatureRequest
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return
	}
	plan, err := h.svc.AddSignature(c.Request.Context(), actor, id, in.Signer, in.Signature)
	h.reply(c, plan, "", err)
}

// execution handles POST /admin/v1/reserve-proposals/:id/execution.
// @Summary Record a Safe execution
// @Description Records the transaction that executed the proposal; the worker checks it on chain before completing anything. Admin only.
// @Tags reserve
// @Accept json
// @Produce json
// @Security StaffAuth
// @Param id path string true "Reserve proposal id"
// @Param body body executionRequest true "Execution transaction hash"
// @Success 200 {object} proposalView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/reserve-proposals/{id}/execution [post]
func (h handler) execution(c *gin.Context) {
	_, actor, err := staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	id, err := httpapi.ParamID(c, idParam)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	var in executionRequest
	if err := httpapi.Bind(c, &in); err != nil {
		h.d.Fail(c, err)
		return
	}
	plan, err := h.svc.RecordExecution(c.Request.Context(), actor, id, in.TxHash)
	h.reply(c, plan, "", err)
}

// abandon handles POST /admin/v1/reserve-proposals/:id/abandon.
// @Summary Abandon a reserve proposal
// @Description Marks a stuck proposal abandoned; it is closed once the chain shows its nonce or index used by something else. Admin only.
// @Tags reserve
// @Produce json
// @Security StaffAuth
// @Param id path string true "Reserve proposal id"
// @Success 200 {object} proposalView
// @Failure 401 {object} httperror.Response "Missing or invalid staff token"
// @Failure 403 {object} httperror.Response "Not active staff, or the staff role may not do this"
// @Failure 404 {object} httperror.Response "Not found"
// @Failure 409 {object} httperror.Response "Conflicts with the current state"
// @Failure 429 {object} httperror.Response "Rate limit exceeded"
// @Router /admin/v1/reserve-proposals/{id}/abandon [post]
func (h handler) abandon(c *gin.Context) {
	_, actor, err := staff(c)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	id, err := httpapi.ParamID(c, idParam)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	plan, err := h.svc.Abandon(c.Request.Context(), actor, id)
	h.reply(c, plan, "", err)
}

// reply writes the proposal view, or the error reply when err or building the view fails.
func (h handler) reply(c *gin.Context, plan Plan, proposer string, err error) {
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	view, err := h.view(c.Request.Context(), plan, proposer)
	if err != nil {
		h.d.Fail(c, err)
		return
	}
	c.JSON(http.StatusOK, view)
}

// summary turns a proposal row into its list shape.
func summary(p model.ReserveProposal) summaryView {
	v := summaryView{
		ID: p.ID, Purpose: p.Purpose, ReferenceID: p.ReferenceID, PlatformWalletID: p.PlatformWalletID, ChainID: p.ChainID,
		Status: p.Status, FailureReason: p.FailureReason, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
	if p.MovementID != uuid.Nil {
		movementID := p.MovementID
		v.MovementID = &movementID
	}
	return v
}

// view builds the full reply for one proposal.
func (h handler) view(ctx context.Context, plan Plan, proposer string) (proposalView, error) {
	v := proposalView{
		summaryView: summary(plan.Proposal), PayoutID: plan.Movement.PayoutID, AssetID: plan.Asset.ID,
		Amount: plan.Movement.Amount.String(), Destination: plan.Destination, Approvals: []string{},
	}
	for _, sg := range plan.Signatures {
		v.Approvals = append(v.Approvals, sg.SignerAddress)
	}
	if plan.Proposal.SafeNonce != nil {
		sv, err := h.safeView(plan)
		if err != nil {
			return v, err
		}
		v.Safe = sv
	}
	if plan.Proposal.SquadsIndex != nil {
		sq := &squadsView{Index: *plan.Proposal.SquadsIndex, VaultMessage: base64.StdEncoding.EncodeToString(plan.Proposal.VaultMessage)}
		ixs, err := h.memberInstructions(ctx, plan, proposer)
		if err != nil {
			return v, err
		}
		for _, ix := range ixs {
			data, err := ix.Data()
			if err != nil {
				return v, err
			}
			iv := instructionView{ProgramID: ix.ProgramID().String(), Data: base64.StdEncoding.EncodeToString(data)}
			for _, a := range ix.Accounts() {
				iv.Accounts = append(iv.Accounts, accountView{PublicKey: a.PublicKey.String(), Signer: a.IsSigner, Writable: a.IsWritable})
			}
			sq.Instructions = append(sq.Instructions, iv)
		}
		v.Squads = sq
	}
	return v, nil
}

// memberInstructions returns what a named Squads member signs now: the create instructions of a prepared payout, or
// what stops an abandoned proposal as the chain stands; nothing otherwise.
func (h handler) memberInstructions(ctx context.Context, plan Plan, member string) ([]sol.Instruction, error) {
	switch {
	case member == "":
		return nil, nil
	case plan.Proposal.Status == StatusPrepared && plan.Proposal.VaultMessage != nil:
		return h.svc.SquadsInstructions(plan, member)
	case plan.Proposal.Status == StatusAbandoned:
		return h.svc.AbandonInstructions(ctx, plan, member)
	}
	return nil, nil
}

// safeView rebuilds the stored SafeTx for signers, with the execTransaction calldata once enough have signed.
func (h handler) safeView(plan Plan) (*safeView, error) {
	if !rebuildable(plan) {
		return &safeView{
			Safe: *plan.Reserve.Address, Nonce: plan.Proposal.SafeNonce.String(), SafeTxHash: *plan.Proposal.SafeTxHash,
			ExecutionTxHash: plan.Proposal.ExecutionTxHash,
		}, nil
	}
	tx, err := safeTransaction(plan, *plan.Proposal.SafeNonce)
	if err != nil {
		return nil, err
	}
	sv := &safeView{
		Safe: *plan.Reserve.Address, To: tx.To.Hex(), Value: "0", Data: "0x" + hex.EncodeToString(tx.Data),
		Nonce: plan.Proposal.SafeNonce.String(), SafeTxHash: *plan.Proposal.SafeTxHash, ExecutionTxHash: plan.Proposal.ExecutionTxHash,
	}
	if plan.Reserve.Threshold != nil {
		sv.Threshold = *plan.Reserve.Threshold
	}
	if plan.Proposal.Status == StatusPrepared {
		exec, err := h.svc.ExecData(plan)
		if err != nil {
			return nil, err
		}
		if exec != nil {
			sv.ExecData = "0x" + hex.EncodeToString(exec)
		}
	}
	return sv, nil
}
