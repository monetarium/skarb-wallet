package libwallet

import "time"

// ActiveMatch is a DEX match still in progress, for the warning shown before
// a quit, a sync off or a network switch would leave it waiting.
type ActiveMatch struct {
	Base, Quote string // the market's coins, as VAR and BTC
	Limit       bool   // a limit order's match, else a market order's
	Sell        bool
	Qty         uint64    // atoms of the base coin
	RedeemBy    time.Time // by when Skarb must redeem the counterparty's contract; as RefundFrom, zero when it does not apply
	RefundFrom  time.Time // from when Skarb can refund the user's own swap
	// OwnStepDue is whether the user's own swap or redeem is the next step:
	// a quit now can fail the match and draw a strike.
	OwnStepDue bool
	// RefundSent is whether the user's refund is out and not confirmed yet: the
	// counterparty's redeem can still beat it, and Skarb must then redeem by
	// RedeemBy.
	RefundSent bool
	// OnHold is the coin whose wallet did not open, so that core does nothing
	// for the match until a repair or a restart opens it; empty with the match running.
	OnHold string
	// Repairable: that wallet can be repaired. Else only a restart helps.
	Repairable bool
	// MaySleep: nothing of the match is urgent. Its swap never got out, and Skarb
	// has only its coins to give back.
	MaySleep bool
}
