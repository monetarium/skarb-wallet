//go:build !android && !ios

package libwallet

import (
	"slices"
	"strings"
	"time"

	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/order"
)

// openTradesWait is how long OpenTrades waits for a busy core: it runs on the
// frame and on the main thread.
const openTradesWait = time.Second

// openTrades is what core has open at a time.
type openTrades struct {
	matches []ActiveMatch
	orders  int
}

// OpenTrades is what leaving core would leave waiting: its active matches, and
// how many orders the server can still match, those in an epoch or booked and
// one still being placed. None with trading off, or with a client starting or
// stopping, which a quit must not wait on.
//
// Core holds an order's lock through a swap's wallet call and through a
// cancel's request to the server, up to a minute. Past openTradesWait it is the
// last read's answer, and one order where that had none: core is busy with it.
func (mgr *AssetsManager) OpenTrades() (matches []ActiveMatch, orders int) {
	c := mgr.runningCore()
	if c == nil || mgr.TradingWalletID() < 0 { // a reset check with trading off keeps a client
		return nil, 0
	}
	return mgr.dex.openTradesWithin(openTradesWait, func() openTrades { return mgr.readOpenTrades(c) })
}

func (d *dexState) openTradesWithin(wait time.Duration, read func() openTrades) ([]ActiveMatch, int) {
	done := make(chan openTrades, 1)
	go func() {
		t := read()
		d.open.Store(&t)
		done <- t
	}()
	select {
	case t := <-done:
		return t.matches, t.orders
	case <-time.After(wait):
	}
	if t := d.open.Load(); t != nil && (len(t.matches) > 0 || t.orders > 0) {
		return t.matches, t.orders
	}
	return nil, 1
}

// holdOff takes the hold of a coin whose wallet is open again off the last read:
// core can be busy right after a repair, with the redeem that waited for it.
func (d *dexState) holdOff(coin string) {
	last := d.open.Load()
	if last == nil {
		return
	}
	t := openTrades{matches: slices.Clone(last.matches), orders: last.orders}
	for i := range t.matches {
		if m := &t.matches[i]; m.OnHold == coin {
			m.OnHold, m.Repairable = "", false
		}
	}
	d.open.CompareAndSwap(last, &t) // a read since is newer
}

func (mgr *AssetsManager) readOpenTrades(c orderCore) (t openTrades) {
	if mgr.dex.placing.Load() { // before the read, or it could end in between and count nowhere
		t.orders++
	}
	state := mgr.openedWallets(c) // before the read, which the login's end could follow
	active, _, err := c.ActiveOrders()
	if err != nil {
		log.Errorf("Reading the DEX's active orders: %v", err)
		return t
	}
	t.orders += matchableOrders(active)
	if c.Active() { // else not logged in, when no swap progresses anyway
		t.matches = activeMatchRows(dexNets[mgr.NetType()], active, time.Now(), state)
	}
	return t
}

// openedWallets is core's WalletState once the login is over: during it the
// wallets are still locked, which onHold would take for not opened. So it would
// the wallet under repair: that one is told as open.
func (mgr *AssetsManager) openedWallets(c orderCore) func(uint32) *core.WalletState {
	if mgr.dex.unloaded.Load() == nil {
		return nil
	}
	return func(id uint32) *core.WalletState {
		if mgr.dex.repair.isRunning(id) {
			return &core.WalletState{Running: true, Open: true}
		}
		return c.WalletState(id)
	}
}

// onlyRedeemLeft is whether each running match has only its redeem left, or, not
// revoked yet, waits for the counterparty: the user's swap is sent and not on its
// way back. One on record and not known as sent needs its wallet: to send it, or
// to give its coins back.
func onlyRedeemLeft(matches []*core.Match) bool {
	running := false
	for _, m := range matches {
		if !m.Active || m.IsCancel {
			continue
		}
		if m.Swap == nil || m.Refund != nil || (m.Revoked || m.SwapUnsent) && m.Status < order.MakerRedeemed {
			return false
		}
		running = true
	}
	return running
}

func matchableOrders(orders map[string][]*core.Order) (n int) {
	for _, ords := range orders {
		for _, o := range ords {
			if o.Status == order.OrderStatusEpoch || o.Status == order.OrderStatusBooked {
				n++
			}
		}
	}
	return n
}

func activeMatchRows(net dex.Network, orders map[string][]*core.Order, now time.Time, state func(uint32) *core.WalletState) (rows []ActiveMatch) {
	for _, ords := range orders {
		for _, o := range ords {
			for _, m := range o.Matches {
				if !m.Active || m.IsCancel {
					continue
				}
				tm := tradingMatch(net, m)
				redeemBy, refundFrom := tm.Times(now)
				held := onHold(o, []*core.Match{m}, state)
				rows = append(rows, ActiveMatch{
					Base:       strings.ToUpper(o.BaseSymbol),
					Quote:      strings.ToUpper(o.QuoteSymbol),
					Limit:      o.Type == order.LimitOrderType,
					Sell:       o.Sell,
					Qty:        m.Qty,
					RedeemBy:   redeemBy,
					RefundFrom: refundFrom,
					OwnStepDue: ownStepDue(m),
					RefundSent: m.Refund != nil,
					OnHold:     held,
					Repairable: repairable(held, state),
					MaySleep:   held == "" && maySleep(o, m, &tm, now, state),
				})
			}
		}
	}
	return rows
}

// maySleep is whether the match, not on hold, only waits for core to end it: its
// swap is past its lock time and not known as sent or refunded, and the wallet that
// pays it is synced and has a peer, so that core can tell. Core does so at its next tick:
// until then the swap may be out, and a taker's redeem be due by the maker's lock time.
func maySleep(o *core.Order, m *core.Match, tm *TradingMatch, now time.Time, state func(uint32) *core.WalletState) bool {
	if state == nil || !m.SwapUnsent || !m.Revoked || m.Refund != nil || m.Status >= order.MakerRedeemed || now.Before(tm.RefundFrom) || now.Before(tm.RedeemBy) {
		return false
	}
	from := o.QuoteID
	if o.Sell {
		from = o.BaseID
	}
	st := state(from)
	return st != nil && st.Open && st.Synced && st.PeerCount > 0
}

// onHold is the coin whose wallet keeps core from running these matches of a
// loaded order: core skips it while a wallet is not both connected and unlocked
// at once with the password, so one connected since, by a balance read, still
// counts. So does a BTC or LTC wallet that a failed repair left closed or locked
// under a running order, unless only the redeem is left, which takes the other wallet.
// Empty with the matches running, on their way to, or with no state to read.
func onHold(o *core.Order, matches []*core.Match, state func(uint32) *core.WalletState) string {
	if state == nil {
		return ""
	}
	from := o.QuoteID
	if o.Sell {
		from = o.BaseID
	}
	for _, id := range []uint32{o.BaseID, o.QuoteID} {
		st := state(id)
		if o.ReadyToTick && (!slices.Contains(nativeWallets, id) || !closedWallet(st) || id == from && onlyRedeemLeft(matches)) {
			continue
		}
		if notOpened(st) || !st.Open {
			return coinSymbol(id)
		}
	}
	return ""
}

// repairable is whether the wallet on hold is one a repair makes again: BTC or
// LTC, and loaded by core.
func repairable(coin string, state func(uint32) *core.WalletState) bool {
	id, ok := coinID(coin)
	return ok && slices.Contains(nativeWallets, id) && state(id) != nil
}

// redeemBy is the redeem deadline Orders shows, from the match time: for a
// maker the taker's lock time less core's redeem margin of 1/8 of it, for a
// taker the maker's lock time.
func redeemBy(net dex.Network, side order.MatchSide, stamp uint64) time.Time {
	matched := time.UnixMilli(int64(stamp)).UTC()
	if side == order.Maker {
		taker := dex.LockTimeTaker(net)
		return matched.Add(taker - taker/8)
	}
	return matched.Add(dex.LockTimeMaker(net))
}

// refundFrom is from when the user's own swap can be refunded: its lock time,
// from the match time.
func refundFrom(net dex.Network, side order.MatchSide, stamp uint64) time.Time {
	matched := time.UnixMilli(int64(stamp)).UTC()
	if side == order.Maker {
		return matched.Add(dex.LockTimeMaker(net))
	}
	return matched.Add(dex.LockTimeTaker(net))
}

// ownStepDue is whether the match waits on the user's own swap or redeem,
// the step whose delay past the server's broadcast timeout draws a strike.
// A revoked match draws none.
func ownStepDue(m *core.Match) bool {
	if m.Revoked {
		return false
	}
	if m.Side == order.Maker {
		return m.Status == order.NewlyMatched || m.Status == order.TakerSwapCast || m.SwapUnsent && m.Status == order.MakerSwapCast
	}
	return m.Status == order.MakerSwapCast || m.SwapUnsent && m.Status == order.TakerSwapCast || m.Status == order.MakerRedeemed
}
