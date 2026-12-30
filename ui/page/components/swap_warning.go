package components

import (
	"slices"
	"strconv"
	"strings"

	"gioui.org/io/event"
	"gioui.org/io/key"

	"github.com/monetarium/monetarium-node/dcrutil"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	libutils "github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/modal"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// SwapWarning is the step that would leave the DEX's active matches and open
// orders waiting, or, for WarnSyncOffAtStart, the state that already does.
type SwapWarning int

const (
	WarnQuit SwapWarning = iota
	WarnSyncOff
	WarnNetworkSwitch
	WarnSyncOffAtStart
	// WarnOnHoldAtStart: a wallet did not open, so swaps wait for its repair or
	// a restart.
	WarnOnHoldAtStart
)

// swapWarnButtons are each step's "keep" and "go ahead" buttons.
var swapWarnButtons = map[SwapWarning][2]string{
	WarnQuit:           {values.StrSwapWarnKeepRunning, values.StrSwapWarnQuit},
	WarnSyncOff:        {values.StrSwapWarnKeepSync, values.StrSwapWarnSyncOff},
	WarnNetworkSwitch:  {values.StrSwapWarnKeepNetwork, values.StrSwapWarnSwitch},
	WarnSyncOffAtStart: {values.StrSwapWarnKeepSyncOff, values.StrSwapWarnSyncOn},
	WarnOnHoldAtStart:  {"", values.StrGotIt}, // the modal draws no button without a text
}

// allOnHold is whether there are swaps and none is running: matches on hold, or,
// with no order open, only those of the coins core did not load.
func allOnHold(matches []libwallet.ActiveMatch, orders int, unloaded []string) bool {
	if len(matches) == 0 {
		return len(unloaded) > 0 && orders == 0
	}
	return !slices.ContainsFunc(matches, func(m libwallet.ActiveMatch) bool { return m.OnHold == "" })
}

// swapWarningLabels are the warning's title and its "keep" and "go ahead"
// buttons. With every swap on hold a quit harms none of them, and a restart is
// what helps; "Cancel" would read as cancelling the open orders named above it.
func swapWarningLabels(matches []libwallet.ActiveMatch, orders int, unloaded []string, kind SwapWarning) (title string, buttons [2]string) {
	title, buttons = values.StrSwapWarnTitle, swapWarnButtons[kind]
	onHold := allOnHold(matches, orders, unloaded)
	switch {
	case kind == WarnOnHoldAtStart || onHold:
		title = values.StrSwapsOnHold
	case len(matches) == 0:
		title = values.StrSwapWarnOrdersTitle
	}
	if kind == WarnOnHoldAtStart && slices.ContainsFunc(matches, func(m libwallet.ActiveMatch) bool { return m.Repairable }) {
		buttons = [2]string{values.StrGotIt, values.StrRepairWallet}
	}
	if kind == WarnQuit && onHold {
		buttons = [2]string{values.StrBack, values.StrExit}
	}
	return title, buttons
}

// NothingOpen is whether a quit would leave nothing waiting, so that WarnQuit's
// dialog would not show.
func NothingOpen(be OpenSwaps) bool {
	matches, orders := be.OpenTrades()
	return !swapWarningDue(matches, orders, be.TradingUnloadedCoins(), WarnQuit)
}

// SwapsActive is whether OpenTrades found a match, whose swap needs the computer
// awake. A coin core did not load does not count: core cannot run its swaps
// before a restart. Nor does a match with nothing urgent left.
func SwapsActive(matches []libwallet.ActiveMatch, _ int) bool {
	return slices.ContainsFunc(matches, func(m libwallet.ActiveMatch) bool { return !m.MaySleep })
}

// OpenSwaps is what the warning asks of libwallet.
type OpenSwaps interface {
	OpenTrades() (matches []libwallet.ActiveMatch, orders int)
	TradingUnloadedCoins() []string
	NetType() libutils.NetworkType
}

// ShowSwapWarning shows the warning when the DEX client has an active match, an
// order the server can still match or a coin core did not load, and returns it;
// proceed runs once the user confirms. With none of them it shows nothing,
// returns nil and leaves proceed to the caller. newNet is the network a switch
// goes to. Of the start's two, WarnSyncOffAtStart does not show for such a coin
// alone, and WarnOnHoldAtStart shows only for one or for a match on hold; its
// proceed opens the repair, so it runs only with a wallet to repair.
func ShowSwapWarning(l *load.Load, nav app.WindowNavigator, kind SwapWarning, newNet libutils.NetworkType, proceed func()) app.Modal {
	return SwapWarningOf(l, l.AssetsManager, nav, kind, newNet, proceed)
}

// SwapWarningOf is ShowSwapWarning for what be has open.
func SwapWarningOf(l *load.Load, be OpenSwaps, nav app.WindowNavigator, kind SwapWarning, newNet libutils.NetworkType, proceed func()) app.Modal {
	matches, orders := be.OpenTrades()
	unloaded := be.TradingUnloadedCoins()
	if !swapWarningDue(matches, orders, unloaded, kind) {
		return nil
	}
	title, buttons := swapWarningLabels(matches, orders, unloaded, kind)
	m := swapWarningModal{modal.NewCustomModal(l).
		Title(values.String(title)).
		Body(swapWarningText(matches, orders, unloaded, kind, be.NetType().Display(), newNet.Display())).
		SetCancelable(true).
		SetNegativeButtonText(values.String(buttons[0])).
		SetPositiveButtonText(values.String(buttons[1])).
		SetPositiveButtonCallback(func(_ bool, _ *modal.InfoModal) bool {
			if buttons[1] != values.StrGotIt {
				proceed()
			}
			return true
		})}
	nav.ShowModal(m)
	return m
}

func swapWarningDue(matches []libwallet.ActiveMatch, orders int, unloaded []string, kind SwapWarning) bool {
	if kind != WarnOnHoldAtStart {
		return len(matches) > 0 || orders > 0 || len(unloaded) > 0 && kind != WarnSyncOffAtStart
	}
	return len(unloaded) > 0 || slices.ContainsFunc(matches, func(m libwallet.ActiveMatch) bool { return m.OnHold != "" })
}

// swapWarningModal leaves Return and Enter alone: on a window opened again for
// the warning, a reflex Return must not quit. Escape keeps the step undone.
type swapWarningModal struct{ *modal.InfoModal }

func (swapWarningModal) KeysToHandle() []event.Filter {
	return []event.Filter{key.Filter{Name: key.NameEscape}}
}

// swapWarningText is the warning's body: first the network line for a switch
// or the sync line at a start with sync off; then a row per match with its
// redeem deadline and its refund's time, each while it applies, after its
// refund's wait; then a paragraph per coin whose wallet did not open, with
// those of unloaded; then the strike line while a running match waits on the
// user's own swap or redeem; then the line on the orders still open.
func swapWarningText(matches []libwallet.ActiveMatch, orders int, unloaded []string, kind SwapWarning, curNet, newNet string) string {
	var paras []string
	switch kind {
	case WarnNetworkSwitch:
		paras = append(paras, values.StringF(values.StrSwapWarnNetwork, curNet, newNet))
	case WarnSyncOffAtStart:
		paras = append(paras, values.String(values.StrSwapWarnSyncIsOff))
	}
	due := false
	onHold := slices.Clone(unloaded)
	repairable := make(map[string]bool)
	for _, m := range matches {
		// shortcut: 8 decimals, as VAR, BTC and LTC, Skarb's only DEX coins; a base
		// coin of another scale needs asset.UnitInfo in activeMatchRows.
		qty := strconv.FormatFloat(dcrutil.Amount(m.Qty).ToCoin(), 'f', -1, 64)
		row := values.StringF(values.StrSwapWarnRow, orderTypeLabel(m), m.Base, m.Quote, qty, m.Base)
		if m.RefundSent {
			row += "\n" + values.String(values.StrSwapWarnRefundSent)
		}
		if !m.RedeemBy.IsZero() {
			row += "\n" + values.StringF(values.StrSwapWarnRedeemBy, m.RedeemBy.Local().Format("2006-01-02 15:04"))
		}
		if !m.RefundFrom.IsZero() {
			row += "\n" + values.StringF(values.StrSwapWarnRefundFrom, m.RefundFrom.Local().Format("2006-01-02 15:04"))
		}
		paras = append(paras, row)
		due = due || m.OwnStepDue && m.OnHold == ""
		if m.OnHold != "" && !slices.Contains(onHold, m.OnHold) {
			onHold = append(onHold, m.OnHold)
			repairable[m.OnHold] = m.Repairable
		}
	}
	for _, coin := range onHold {
		text := values.StrSwapWarnOnHold
		if repairable[coin] {
			text = values.StrSwapWarnRepair
		}
		paras = append(paras, values.StringF(text, coin))
	}
	if due && kind != WarnOnHoldAtStart { // there nobody asked to quit
		strike := values.StrSwapWarnStrike
		if kind == WarnSyncOffAtStart {
			strike = values.StrSwapWarnStrikeSyncOff
		}
		paras = append(paras, values.String(strike))
	}
	if orders > 0 {
		paras = append(paras, values.StringF(values.StrSwapWarnOrders, orders))
	}
	return strings.Join(paras, "\n\n")
}

func orderTypeLabel(m libwallet.ActiveMatch) string {
	switch {
	case m.Limit && m.Sell:
		return values.String(values.StrSwapWarnLimitSell)
	case m.Limit:
		return values.String(values.StrSwapWarnLimitBuy)
	case m.Sell:
		return values.String(values.StrSwapWarnMarketSell)
	}
	return values.String(values.StrSwapWarnMarketBuy)
}
