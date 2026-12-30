//go:build !android && !ios

package libwallet

import (
	"cmp"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/order"
)

// splitOption is the order option of core's wallets that funds an order
// through a split transaction.
const splitOption = "swapsplit"

// orderCore is what the orders use of core.
type orderCore interface {
	MaxBuy(host string, base, quote uint32, rate uint64) (*core.MaxOrderEstimate, error)
	MaxSell(host string, base, quote uint32) (*core.MaxOrderEstimate, error)
	TradingLimits(host string) (userParcels, parcelLimit uint32, err error)
	PreOrder(*core.TradeForm) (*core.OrderEstimate, error)
	Trade(pw []byte, form *core.TradeForm) (*core.Order, error)
	ActiveOrders() (map[string][]*core.Order, map[string][]*core.InFlightOrder, error)
	Orders(*core.OrderFilter) ([]*core.Order, error)
	Active() bool
	WalletState(assetID uint32) *core.WalletState
}

// TradingMostLots is the most lots the form's order can have now: what the
// wallet funds, and no more than the server's limit for the account leaves.
// side is as for OrderQuote. A limit buy needs its price first.
func (mgr *AssetsManager) TradingMostLots(m *TradingMarket, f OrderForm, side []BookOrder) (MostLots, error) {
	c := mgr.runningCore()
	if c == nil {
		return MostLots{}, ErrTradingNotRunning
	}
	return mostLots(c, vardexHosts[mgr.NetType()], m, f, side)
}

func mostLots(c orderCore, host string, m *TradingMarket, f OrderForm, side []BookOrder) (MostLots, error) {
	lots := func(est *core.MaxOrderEstimate, err error) (uint64, error) {
		// shortcut: core's words, as its VAR wallet has no error value for an
		// account with no coin to spend; its BTC and LTC ones answer 0 lots.
		if err != nil && (strings.Contains(err.Error(), "0 VAR available to spend") || strings.Contains(err.Error(), "no funds available")) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		return est.Swap.Lots, nil
	}
	maxBuy := func(rate uint64) (uint64, error) { return lots(c.MaxBuy(host, m.BaseID, m.QuoteID, rate)) }
	var wallet uint64
	var err error
	switch {
	case f.Sell:
		wallet, err = lots(c.MaxSell(host, m.BaseID, m.QuoteID))
	case f.Market:
		wallet, err = mostMarketBuy(side, m.LotSize, maxBuy)
	default:
		wallet, err = maxBuy(m.roundRate(f.Price, false))
	}
	if err != nil {
		return MostLots{}, err
	}
	used, limit, err := c.TradingLimits(host)
	if err != nil {
		return MostLots{}, err
	}
	vardex := uint64(limit-min(used, limit)) * uint64(m.ParcelSize)
	if m.CountsTwice(f, side) {
		vardex /= 2
	}
	if vardex < wallet {
		return MostLots{Lots: vardex, ByVARDEX: true}, nil
	}
	return MostLots{Lots: wallet}, nil
}

// tradeForm is the order as core takes it, for its estimate and for Trade.
func (o NewOrder) tradeForm(host string) *core.TradeForm {
	f := &core.TradeForm{
		Host: host, IsLimit: true, Sell: o.Sell, Base: o.BaseID, Quote: o.QuoteID,
		Qty: o.Qty, Rate: o.Rate, TifNow: o.Now,
	}
	if o.Split {
		f.Options = map[string]string{splitOption: "true"}
	}
	return f
}

// TradingOrderFees estimates the order's fees. The order to place is the one
// it returns: core gives no estimate and no error for an order that only a
// split can fund beside the bond reserve, which then goes out with Split.
func (mgr *AssetsManager) TradingOrderFees(o NewOrder) (OrderFees, error) {
	c := mgr.runningCore()
	if c == nil {
		return OrderFees{}, ErrTradingNotRunning
	}
	return orderFees(c, vardexHosts[mgr.NetType()], o)
}

func orderFees(c orderCore, host string, o NewOrder) (OrderFees, error) {
	for {
		est, err := c.PreOrder(o.tradeForm(host))
		if err != nil {
			return OrderFees{}, coreRefusal(err)
		}
		if est.Swap != nil && est.Swap.Estimate != nil && est.Redeem != nil && est.Redeem.Estimate != nil {
			return OrderFees{Order: o, Swap: est.Swap.Estimate.RealisticWorstCase, SwapHigh: est.Swap.Estimate.MaxFees, Redeem: est.Redeem.Estimate.RealisticWorstCase}, nil
		}
		if o.Split {
			return OrderFees{}, ErrTradingInsufficientFunds // the one way core's estimate fails with no error
		}
		o.Split = true
	}
}

// TradingPlaceOrder places the order and returns its ID. Core checks the
// startup passphrase, its app password. It returns once the server has
// answered; after an error the server may still have the order, which core has
// then dropped: it cannot match. Until it returns, another order is refused with
// ErrTradingOrderOut. noMatch runs, from another goroutine, if an order with Now
// ends with nothing matched while Skarb runs.
func (mgr *AssetsManager) TradingPlaceOrder(o NewOrder, startupPass string, noMatch func()) (string, error) {
	c := mgr.runningCore()
	if c == nil {
		return "", ErrTradingNotRunning
	}
	feed := c.NotificationFeed() // before the order, not to miss its end
	id, err := placeOrder(c, &mgr.dex.placing, vardexHosts[mgr.NetType()], o, startupPass)
	if err != nil || !o.Now {
		feed.ReturnFeed()
		return id, err
	}
	go func() {
		defer feed.ReturnFeed()
		if endedUnmatched(feed.C, id, 10*time.Minute) {
			noMatch()
		}
	}()
	return id, nil
}

// endedUnmatched waits for the end of the order's epoch, and tells whether core
// noted that nothing matched. An executed order with nothing filled is not
// enough: core reads one so too after it refused or missed its match.
func endedUnmatched(feed <-chan core.Notification, id string, timeout time.Duration) bool {
	end := time.After(timeout) // an epoch is under a minute
	for {
		select {
		case <-end:
			return false
		case n := <-feed:
			on, ok := n.(*core.OrderNote)
			if !ok || on.Order == nil || on.Order.ID.String() != id || on.Order.Status == order.OrderStatusEpoch {
				continue
			}
			return on.Topic() == core.TopicNoMatch
		}
	}
}

// placeOrder holds placing while core has the order.
func placeOrder(c orderCore, placing *atomic.Bool, host string, o NewOrder, startupPass string) (string, error) {
	if !placing.CompareAndSwap(false, true) {
		return "", ErrTradingOrderOut
	}
	defer placing.Store(false)
	if startupPass == "" { // core trades unchecked with no password while its wallets are unlocked
		return "", ErrStartupPassphraseRequired
	}
	ord, err := c.Trade([]byte(startupPass), o.tradeForm(host))
	if err != nil {
		return "", coreRefusal(err)
	}
	return ord.ID.String(), nil
}

// TradingCancelOrder asks the server to cancel a booked order. The order is
// canceled at the end of its epoch, unless it matches first.
func (mgr *AssetsManager) TradingCancelOrder(id string) error {
	c := mgr.runningCore()
	if c == nil {
		return ErrTradingNotRunning
	}
	oid, err := hex.DecodeString(id)
	if err != nil {
		return err
	}
	return c.Cancel(oid)
}

// TradingOpenOrders lists the orders in an epoch, booked or with an active
// match, newest first.
func (mgr *AssetsManager) TradingOpenOrders() ([]TradingOrder, error) {
	c := mgr.runningCore()
	if c == nil {
		return nil, ErrTradingNotRunning
	}
	return openOrders(c, dexNets[mgr.NetType()], vardexHosts[mgr.NetType()], mgr.openedWallets(c))
}

func openOrders(c orderCore, net dex.Network, host string, state func(uint32) *core.WalletState) ([]TradingOrder, error) {
	active, _, err := c.ActiveOrders()
	if err != nil {
		return nil, err
	}
	open := tradingOrders(net, active[host], nil)
	for _, o := range active[host] {
		i := slices.IndexFunc(open, func(t TradingOrder) bool { return t.ID == o.ID.String() })
		open[i].OnHold = onHold(o, o.Matches, state)
	}
	return open, nil
}

// TradingPastOrders lists every other order, newest first. It reads them all
// from core's database, so not at each tick.
func (mgr *AssetsManager) TradingPastOrders() ([]TradingOrder, error) {
	c := mgr.runningCore()
	if c == nil {
		return nil, ErrTradingNotRunning
	}
	return pastOrders(c, dexNets[mgr.NetType()], vardexHosts[mgr.NetType()])
}

func pastOrders(c orderCore, net dex.Network, host string) ([]TradingOrder, error) {
	open, err := openOrders(c, net, host, nil)
	if err != nil {
		return nil, err
	}
	all, err := c.Orders(&core.OrderFilter{Hosts: []string{host}}) // N 0: all of them
	if err != nil {
		return nil, err
	}
	past := tradingOrders(net, all, open)
	for i := range past {
		past[i].Past = true
	}
	return past, nil
}

// tradingOrders maps core's orders, but for those in without, newest first.
func tradingOrders(net dex.Network, ords []*core.Order, without []TradingOrder) []TradingOrder {
	out := make([]TradingOrder, 0, len(ords))
	for _, o := range ords {
		id := o.ID.String()
		if !slices.ContainsFunc(without, func(w TradingOrder) bool { return w.ID == id }) {
			out = append(out, tradingOrder(net, o))
		}
	}
	slices.SortFunc(out, func(a, b TradingOrder) int {
		return cmp.Or(b.Placed.Compare(a.Placed), cmp.Compare(a.ID, b.ID))
	})
	return out
}

func tradingOrder(net dex.Network, o *core.Order) TradingOrder {
	r := core.OrderReader{Order: o}
	t := TradingOrder{
		ID: o.ID.String(), Base: coinSymbol(o.BaseID), Quote: coinSymbol(o.QuoteID),
		Sell: o.Sell, Immediate: o.TimeInForce == order.ImmediateTiF,
		Rate: o.Rate, Qty: o.Qty, Placed: time.UnixMilli(int64(o.Stamp)),
		Filled: r.FilledPercent(), Settled: r.SettledPercent(),
		Status: orderStatus(o),
	}
	for _, m := range o.Matches {
		if m.IsCancel {
			continue
		}
		t.Settling = t.Settling || m.Active
		t.Matches = append(t.Matches, tradingMatch(net, m))
	}
	return t
}

func orderStatus(o *core.Order) OrderStatus {
	switch o.Status {
	case order.OrderStatusBooked:
		if o.Cancelling {
			return OrderCanceling
		}
		return OrderBooked
	case order.OrderStatusExecuted:
		if o.Filled == 0 {
			return OrderNoMatch
		}
		return OrderExecuted
	case order.OrderStatusCanceled:
		return OrderCanceled
	case order.OrderStatusRevoked:
		return OrderRevoked
	}
	return OrderPending
}

func tradingMatch(net dex.Network, m *core.Match) TradingMatch {
	coin := func(c *core.Coin) string {
		if c == nil {
			return ""
		}
		return c.StringID
	}
	return TradingMatch{
		ID: m.MatchID.String(), Maker: m.Side == order.Maker,
		Active: m.Active, Revoked: m.Revoked, Confirmed: m.Status == order.MatchConfirmed,
		Rate: m.Rate, Qty: m.Qty,
		RedeemBy: redeemBy(net, m.Side, m.Stamp), RefundFrom: refundFrom(net, m.Side, m.Stamp),
		SwapUnsent: m.SwapUnsent,
		Swap:       coin(m.Swap), CounterSwap: coin(m.CounterSwap),
		Redeem: coin(m.Redeem), CounterRedeem: coin(m.CounterRedeem), Refund: coin(m.Refund),
	}
}

// TradingOrderNotes reads the notes core stored on the order. Core sorts every
// note it has for it, and nothing removes old ones: not for each frame.
func (mgr *AssetsManager) TradingOrderNotes(id string) (OrderNotes, error) {
	c := mgr.runningCore()
	if c == nil {
		return nil, ErrTradingNotRunning
	}
	notes, _, err := c.Notifications(0) // all of them
	if err != nil {
		return nil, err
	}
	return orderNotes(notes, id), nil
}

func orderNotes(notes []*db.Notification, id string) (out OrderNotes) {
	for _, n := range notes {
		if id != "" && strings.Contains(n.DetailText, id) {
			out = append(out, OrderNote{Topic: OrderTopic(n.TopicID), Time: time.UnixMilli(int64(n.TimeStamp)), Text: n.DetailText})
		}
	}
	return out
}

// WatchTradingOrderNotes runs changed after core stores a note that names the
// order, from another goroutine, until stop.
func (mgr *AssetsManager) WatchTradingOrderNotes(id string, changed func()) (stop func(), err error) {
	c := mgr.runningCore()
	if c == nil {
		return nil, ErrTradingNotRunning
	}
	feed := c.NotificationFeed()
	done := make(chan struct{})
	go watchNotes(feed.C, done, id, changed)
	var once sync.Once
	return func() { once.Do(func() { close(done); feed.ReturnFeed() }) }, nil
}

func watchNotes(feed <-chan core.Notification, done <-chan struct{}, id string, changed func()) {
	for {
		select {
		case <-done:
			return
		case n := <-feed:
			if n.Severity() >= db.Success && strings.Contains(n.Details(), id) { // core stores these
				changed()
			}
		}
	}
}

// Side is every order an order of the user's can match, best first: the asks
// for a buy, the bids for a sell.
func (b *tradingBook) Side(sell bool) ([]BookOrder, error) {
	if b.closed.Load() {
		return nil, ErrTradingBookClosed
	}
	ords, _, err := b.ob.BestNOrders(math.MaxInt, !sell)
	if err != nil {
		return nil, fmt.Errorf("reading the order book: %w", err)
	}
	out := make([]BookOrder, len(ords))
	for i, o := range ords {
		out[i] = BookOrder{Rate: o.Rate, Qty: o.Quantity}
	}
	return out, nil
}

// TradingWalletsReady is the first of the market's two wallets that an order
// has to wait for, the base coin's before the quote coin's; State is
// WalletReady with none.
func (mgr *AssetsManager) TradingWalletsReady(m *TradingMarket) (WalletWait, error) {
	c := mgr.runningCore()
	if c == nil {
		return WalletWait{}, ErrTradingNotRunning
	}
	w := mgr.WalletWithID(mgr.TradingWalletID())
	wait := mgr.dex.repair.waitFor(walletsReady(m, c.WalletState, w != nil && !w.IsConnectedToNetwork() && !w.IsSyncing()))
	if wait.State == WalletReady {
		wait = mgr.dex.repair.settling(c, m)
	}
	return wait, nil
}

func walletsReady(m *TradingMarket, state func(uint32) *core.WalletState, varSyncOff bool) WalletWait {
	for _, w := range []struct {
		coin string
		id   uint32
	}{{m.Base, m.BaseID}, {m.Quote, m.QuoteID}} {
		st := state(w.id)
		switch {
		case w.id == mon.BipID && varSyncOff:
			return WalletWait{Coin: w.coin, State: WalletSyncOff}
		case st == nil:
			return WalletWait{Coin: w.coin, State: WalletNotLoaded}
		case !st.Running:
			return WalletWait{Coin: w.coin, State: WalletNotOpened}
		case !st.Synced:
			return WalletWait{Coin: w.coin, State: WalletSyncing, Percent: min(int(st.SyncProgress*100), 99)}
		case st.PeerCount == 0: // synced as of when it last had peers
			return WalletWait{Coin: w.coin, State: WalletSyncing, Percent: -1}
		}
	}
	return WalletWait{}
}
