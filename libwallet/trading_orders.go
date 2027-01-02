package libwallet

import (
	"errors"
	"math"
	"math/bits"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// ErrTradingOrderOut refuses an order while core has not returned from the one
// before: the server may still take it, and My orders does not show it yet.
var ErrTradingOrderOut = errors.New("trading_order_out")

// OrderForm is what the user set on the order form. Price is in atoms of the
// quote coin per whole base coin; a market order has none.
type OrderForm struct {
	Sell, Market, Immediate bool
	Lots, Price             uint64
}

// NewOrder is an order as the form showed it and as it is placed. Every kind
// goes out as a limit order: a market order at its price limit, with Now.
type NewOrder struct {
	BaseID, QuoteID uint32
	Sell            bool
	Now             bool   // fill now, book nothing: core's TifNow
	Qty             uint64 // atoms of the base coin
	Rate            uint64
	Split           bool // fund it through a split, see TradingOrderFees
}

// OrderQuote is an order with what it gives and gets, before fees: atoms of
// the quote coin for the one and of the base coin for the other.
type OrderQuote struct {
	Order     NewOrder
	Give, Get uint64 // a market order's are estimates from the book
	GiveMost  uint64 // a market buy's, all filled at the price limit
	GetLeast  uint64 // a market sell's, if it fills in full
	// Short: the book holds fewer lots than a market order asks for, OnOffer.
	Short   bool
	OnOffer uint64
}

// OrderQuote works out the form's order. side is the whole other side of the
// book, best first. ok is false when there is nothing to place: no lots or no
// price yet, too few lots on offer, or amounts past what a coin can have.
func (m *TradingMarket) OrderQuote(f OrderForm, side []BookOrder) (q OrderQuote, ok bool) {
	hi, qty := bits.Mul64(f.Lots, m.LotSize)
	if qty == 0 || hi > 0 || qty > math.MaxInt64 {
		return q, false
	}
	rate, estimate := m.roundRate(f.Price, f.Sell), uint64(0)
	if f.Market {
		var held uint64
		if rate, estimate, held = fill(side, qty); held < qty {
			q.Short, q.OnOffer = true, held/m.LotSize
			return q, false
		}
	}
	atRate, ok := quoteAtoms(rate, qty)
	if rate == 0 || !ok {
		return q, false
	}
	q.Order = NewOrder{BaseID: m.BaseID, QuoteID: m.QuoteID, Sell: f.Sell, Now: f.Market || f.Immediate, Qty: qty, Rate: rate}
	quote := atRate
	if f.Market {
		quote = estimate
	}
	switch {
	case f.Sell && f.Market:
		q.GetLeast = atRate
	case f.Market:
		q.GiveMost = atRate
	}
	if f.Sell {
		q.Give, q.Get = qty, quote
	} else {
		q.Give, q.Get = quote, qty
	}
	return q, true
}

// PriceTooLow is whether the form's price, or a market order's price limit, is
// below the market's lowest, which core and the server refuse. The book's can
// be: the server keeps the orders booked before its lowest price went up.
func (m *TradingMarket) PriceTooLow(f OrderForm, q OrderQuote) bool {
	if f.Market {
		return q.Order.Rate > 0 && q.Order.Rate < m.MinPrice
	}
	return f.Price > 0 && f.Price < m.MinPrice && m.roundRate(f.Price, f.Sell) < m.MinPrice
}

// roundRate is the price on the market's rate step, never worse for the user: a
// sell's rounded up, a buy's down. 0 if none is that high.
func (m *TradingMarket) roundRate(rate uint64, sell bool) uint64 {
	if m.RateStep == 0 || rate%m.RateStep == 0 {
		return rate
	}
	down := rate - rate%m.RateStep
	if !sell {
		return down
	}
	if down > math.MaxUint64-m.RateStep {
		return 0
	}
	return down + m.RateStep
}

// FirstPrice is the price the form starts from: the best of the other side,
// else the last trade's, else 0.
func (m *TradingMarket) FirstPrice(sell bool, side []BookOrder) uint64 {
	switch {
	case len(side) > 0:
		return m.roundRate(side[0].Rate, sell)
	case m.Spot != nil:
		return m.roundRate(m.Spot.Rate, sell)
	}
	return 0
}

// fill takes qty from the side, best first: the rate of the last order it
// takes from, what that is in the quote coin, and how much of qty was there.
func fill(side []BookOrder, qty uint64) (limit, quote, held uint64) {
	for _, o := range side {
		if held == qty {
			break
		}
		part := min(o.Qty, qty-held)
		atoms, ok := quoteAtoms(o.Rate, part)
		if !ok || atoms > math.MaxInt64-quote {
			break
		}
		limit, quote, held = o.Rate, quote+atoms, held+part
	}
	return limit, quote, held
}

// quoteAtoms is qty base atoms at the rate, rounded down, as core's
// calc.BaseToQuote has it; ok is false past what an amount can hold.
func quoteAtoms(rate, qty uint64) (atoms uint64, ok bool) {
	hi, lo := bits.Mul64(rate, qty)
	if hi >= 1e8 {
		return 0, false
	}
	atoms, _ = bits.Div64(hi, lo, 1e8)
	return atoms, atoms <= math.MaxInt64
}

// MostLots is the most lots an order can have now.
type MostLots struct {
	Lots     uint64
	ByVARDEX bool // the server's limit holds it, not the wallet
}

// CountsTwice is whether the server counts the order twice against the
// account's limit, as one that can fill at once.
func (m *TradingMarket) CountsTwice(f OrderForm, side []BookOrder) bool {
	if f.Market || f.Immediate {
		return true
	}
	price := m.roundRate(f.Price, f.Sell)
	if price == 0 || len(side) == 0 {
		return false
	}
	if f.Sell {
		return price <= side[0].Rate
	}
	return price >= side[0].Rate
}

// mostMarketBuy is the largest count of lots the asks hold that funded allows
// at that count's own price limit. A higher limit never funds more.
func mostMarketBuy(asks []BookOrder, lotSize uint64, funded func(rate uint64) (uint64, error)) (uint64, error) {
	type level struct{ rate, lots uint64 } // lots: held up to this rate
	var levels []level
	var held uint64
	for _, o := range asks {
		held += o.Qty / lotSize
		if n := len(levels); n > 0 && levels[n-1].rate == o.Rate {
			levels[n-1].lots = held
		} else {
			levels = append(levels, level{o.Rate, held})
		}
	}
	var err error
	lotsAt := func(i int) (n uint64) {
		if err == nil {
			n, err = funded(levels[i].rate)
		}
		return n
	}
	// The first level whose lots are not all funded at its rate.
	i := sort.Search(len(levels), func(i int) bool { return lotsAt(i) < levels[i].lots })
	if err != nil || len(levels) == 0 {
		return 0, err
	}
	if i == len(levels) {
		return held, nil
	}
	var below uint64
	if i > 0 {
		below = levels[i-1].lots
	}
	return max(below, lotsAt(i)), err
}

// OrderFees is an order's fees as core estimates them, at its worst case: one
// swap and one redeem transaction per lot at today's rates.
type OrderFees struct {
	Order NewOrder // the order they are for, with Split as it must go out
	Swap  uint64   // in the coin given
	// SwapHigh is Swap at the highest rate the server may give a match. No
	// upper bound: change too small to keep goes to the fee too, and other
	// coins than the estimate's can fund the order.
	SwapHigh uint64
	Redeem   uint64 // in the coin got
}

// OrderStatus is an order's status in My orders.
type OrderStatus int

const (
	OrderPending OrderStatus = iota // in its epoch, not matched or booked yet
	OrderBooked
	OrderCanceling
	OrderExecuted
	OrderNoMatch
	OrderCanceled
	OrderRevoked
)

// TradingOrder is one of the user's orders.
type TradingOrder struct {
	ID              string
	Base, Quote     string
	Sell, Immediate bool
	Rate, Qty       uint64
	Placed          time.Time
	Filled, Settled string // percent, as core has them
	Status          OrderStatus
	Settling        bool   // a match is active
	Past            bool   // core does not run it, whatever its status
	OnHold          string // as ActiveMatch's; an open order's only
	Matches         []TradingMatch
}

// Cancelable: only a booked order with no cancel under way. A past one still
// on record as booked is of a wallet core did not open: core refuses its cancel.
func (o *TradingOrder) Cancelable() bool { return o.Status == OrderBooked && !o.Past }

// TradingMatch is a match of an order. The last five are transactions, empty
// until sent.
type TradingMatch struct {
	ID                                               string
	Maker                                            bool
	Active, Revoked, Confirmed                       bool // Confirmed: core is done with it
	Rate, Qty                                        uint64
	RedeemBy, RefundFrom                             time.Time // by the lock times, see Times
	SwapUnsent                                       bool      // Swap is on record, and not known as sent
	Swap, CounterSwap, Redeem, CounterRedeem, Refund string
}

// swapSent is whether the user's swap is known as sent.
func (m *TradingMatch) swapSent() bool { return m.Swap != "" && !m.SwapUnsent }

// makerRedeemed is whether the maker's redeem is on record, whichever side the
// user is on: from then on no swap is refunded.
func (m *TradingMatch) makerRedeemed() bool {
	if m.Maker {
		return m.Redeem != ""
	}
	return m.CounterRedeem != ""
}

// Times are the two times shown for a match, each zero when it does not apply:
// by when Skarb must redeem the counterparty's swap, and from when it can
// refund the user's.
func (m *TradingMatch) Times(now time.Time) (redeemBy, refundFrom time.Time) {
	if !m.Active {
		return
	}
	if now.Before(m.RedeemBy) && (!m.Revoked || m.CounterSwap != "") {
		redeemBy = m.RedeemBy
	}
	// Past it, core gives back the coins of a swap that never got out.
	if m.Swap != "" && m.Refund == "" && !m.makerRedeemed() && (!m.SwapUnsent || now.Before(m.RefundFrom)) {
		refundFrom = m.RefundFrom
	}
	return
}

// waitsForRefund: the user's swap is out and can be refunded, and nothing has
// ended the match otherwise.
func (m *TradingMatch) waitsForRefund(now time.Time) bool {
	return m.swapSent() && !now.Before(m.RefundFrom) && m.Refund == "" && !m.makerRedeemed()
}

// OrderTopic is the topic of a note core stores on an order.
type OrderTopic string

// The topics My orders reads; core's own names.
const (
	NoteRefundNotConfirmed OrderTopic = "RefundNotConfirmed"
	NoteSwapSpent          OrderTopic = "SwapSpent"
	NoteRefundFailure      OrderTopic = "RefundFailure"
	NoteMatchesRefunded    OrderTopic = "MatchesRefunded"
	NoteAuditRefused       OrderTopic = "AuditRefused"
	NoteMatchRefused       OrderTopic = "MatchRefused"
	NoteSwapRefunded       OrderTopic = "SwapRefunded"
	NoteRedemptionError    OrderTopic = "RedemptionError"
	NoteSwapSendError      OrderTopic = "SwapSendError"
	NoteMatchRecoveryError OrderTopic = "MatchRecoveryError"
)

// MatchSwapUnsent is no note of core's: a match revoked or past its swap's lock
// time, with the swap on record and not known as sent. Core gives its coins back
// once it can tell.
const MatchSwapUnsent OrderTopic = "MatchSwapUnsent"

// OrderNote is a note core stored on an order. Core has no field for what it is
// about: its English text names the order and, for some topics, the match or
// the refund.
type OrderNote struct {
	Topic OrderTopic
	Time  time.Time
	Text  string
}

// OrderNotes are those of one order.
type OrderNotes []OrderNote

// last is when the topic was last noted, zero if never.
func (ns OrderNotes) last(topic OrderTopic) (t time.Time) {
	for _, n := range ns {
		if n.Topic == topic && n.Time.After(t) {
			t = n.Time
		}
	}
	return t
}

// names is whether a note of the topic names id in its text.
func (ns OrderNotes) names(topic OrderTopic, id string) bool {
	for _, n := range ns {
		if n.Topic == topic && id != "" && strings.Contains(n.Text, id) {
			return true
		}
	}
	return false
}

// MatchState is what My orders says about a match.
type MatchState int

const (
	MatchMatched MatchState = iota
	MatchYourSwap
	MatchTheirSwap
	MatchTheyRedeemed
	MatchYouRedeemed
	MatchComplete
	MatchRedeemConfirmed
	MatchRefundSent
	MatchRefunded
	MatchRefundNotConfirmed
	MatchSwapRefunded // the counterparty refunded before the user redeemed
	MatchRevoked
)

// matchTokenLen is how much of a match's ID core's notes name it by.
const matchTokenLen = 8

// State is the first that applies.
func (m *TradingMatch) State(notes OrderNotes) MatchState {
	switch {
	case len(m.ID) >= matchTokenLen && notes.names(NoteSwapRefunded, m.ID[:matchTokenLen]):
		return MatchSwapRefunded
	case m.Refund != "" && m.Active:
		return MatchRefundSent
	case notes.names(NoteRefundNotConfirmed, m.Refund):
		return MatchRefundNotConfirmed
	case m.Refund != "":
		return MatchRefunded
	case m.Redeem != "" && m.Confirmed:
		return MatchRedeemConfirmed
	case m.Redeem != "" && m.Maker && m.CounterRedeem != "":
		return MatchComplete
	case m.Redeem != "":
		return MatchYouRedeemed
	case !m.Maker && m.CounterRedeem != "":
		return MatchTheyRedeemed
	case m.Revoked:
		return MatchRevoked
	case !m.swapSent() && m.CounterSwap == "":
		return MatchMatched
	case !m.swapSent(), m.Maker && m.CounterSwap != "":
		return MatchTheirSwap
	}
	return MatchYourSwap
}

// coreStarted is when the DEX client last started, in ms.
var coreStarted atomic.Int64

// Lines are the topics to show on the order, each while it applies. Core's
// notes name no match, so one can stand for another match of the order.
func (o *TradingOrder) Lines(notes OrderNotes, now time.Time) (lines []OrderTopic) {
	// By the match itself: a kill leaves no note.
	for _, l := range []struct {
		topic  OrderTopic
		failed bool
	}{{NoteSwapSendError, false}, {MatchSwapUnsent, true}} {
		if !o.Past && slices.ContainsFunc(o.Matches, func(m TradingMatch) bool {
			failed := m.Revoked || !now.Before(m.RefundFrom)
			return m.Active && m.SwapUnsent && m.Refund == "" && failed == l.failed && !m.makerRedeemed()
		}) {
			lines = append(lines, l.topic)
		}
	}
	for _, l := range []struct {
		topic   OrderTopic
		applies func(m *TradingMatch) bool // on any match
	}{
		// Core does not redeem or swap for the match until the next start, whose
		// check may pass: only a note since its last start counts.
		{NoteMatchRecoveryError, func(m *TradingMatch) bool {
			return m.Active && m.CounterSwap != "" && m.Redeem == "" && m.Refund == "" && notes.last(NoteMatchRecoveryError).UnixMilli() >= coreStarted.Load()
		}},
		{NoteRedemptionError, func(m *TradingMatch) bool {
			if !m.Active || m.Redeem != "" {
				return false
			}
			if m.Maker {
				return m.CounterSwap != "" && now.Before(m.RedeemBy) // revoked or not
			}
			return m.CounterRedeem != ""
		}},
		{NoteSwapSendError, func(m *TradingMatch) bool {
			return m.Active && !m.Revoked && m.Swap == "" && (m.Maker || m.CounterSwap != "")
		}},
		{NoteSwapSpent, func(m *TradingMatch) bool { return m.waitsForRefund(now) }},
		{NoteRefundFailure, func(m *TradingMatch) bool {
			if m.Refund != "" { // lost, and not sent again
				return m.Active && notes.last(NoteRefundFailure).After(notes.last(NoteMatchesRefunded))
			}
			return m.Active && m.waitsForRefund(now)
		}},
		{NoteAuditRefused, func(m *TradingMatch) bool {
			return m.CounterSwap == "" && (m.Maker && m.Redeem == "" || !m.Maker && m.Swap == "")
		}},
	} {
		if notes.last(l.topic).IsZero() || slices.Contains(lines, l.topic) {
			continue
		}
		for i := range o.Matches {
			if l.applies(&o.Matches[i]) {
				lines = append(lines, l.topic)
				break
			}
		}
	}
	if !notes.last(NoteMatchRefused).IsZero() {
		lines = append(lines, NoteMatchRefused)
	}
	return lines
}
