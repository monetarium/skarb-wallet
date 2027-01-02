package trading

import (
	"errors"
	"sync"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/widget/material"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// repairCoins are the coins whose wallet Skarb can repair.
var repairCoins = []string{"BTC", "LTC"}

// repairMinutes is about how long a repaired wallet takes to sync, by the
// measured rates of its headers on mainnet.
var repairMinutes = map[string]int{"BTC": 10, "LTC": 45}

// repairBackend is what a repair asks of libwallet; the AssetsManager.
type repairBackend interface {
	VerifyStartupPassphrase(pass string) error
	TradingWalletRepair(symbol string) libwallet.WalletRepair
	RepairTradingWallet(symbol, startupPass string) (repaired bool, err error)
}

// repairOffered is whether the state has the button.
func repairOffered(s libwallet.WalletRepair) bool {
	return s == libwallet.RepairNotOpened || s == libwallet.RepairStuck
}

// walletClosed is whether core can read nothing of the wallet in the state.
func walletClosed(s libwallet.WalletRepair) bool {
	return s == libwallet.RepairNotOpened || s == libwallet.RepairRunning
}

// repairText is the state's line, empty with nothing to say.
func repairText(coin string, s libwallet.WalletRepair) string {
	switch s {
	case libwallet.RepairNotOpened:
		return values.StringF(values.StrWalletToRepair, coin)
	case libwallet.RepairStuck:
		return values.StringF(values.StrWalletStuck, coin)
	case libwallet.RepairRunning:
		return values.StringF(values.StrWalletRepairing, coin)
	case libwallet.RepairScanning:
		return values.StringF(values.StrWalletRepairScan, coin, repairMinutes[coin])
	case libwallet.RepairScanStuck:
		return values.StringF(values.StrWalletRepairScanStuck, coin)
	case libwallet.RepairRestart:
		return values.StringF(values.StrWalletRepairRestart, coin)
	}
	return ""
}

// repairBlock is a coin's line on its repair, with the button while one is
// offered.
type repairBlock struct {
	*load.Load
	be     repairBackend
	coin   string
	button cryptomaterial.Button
}

func newRepairBlock(l *load.Load, be repairBackend, coin string) *repairBlock {
	return &repairBlock{Load: l, be: be, coin: coin, button: l.Theme.Button(values.String(values.StrRepairWallet))}
}

// handle opens the dialog on a click; changed runs off the frame once the
// repair has answered.
func (b *repairBlock) handle(gtx C, win app.WindowNavigator, s libwallet.WalletRepair, changed func()) {
	if b.button.Clicked(gtx) && repairOffered(s) {
		win.ShowModal(newRepairModal(b.Load, b.be, b.coin, changed))
	}
}

func (b *repairBlock) layout(gtx C, s libwallet.WalletRepair) D {
	text := repairText(b.coin, s)
	if text == "" {
		return D{}
	}
	l := b.Theme.Body2(text)
	if repairOffered(s) || s == libwallet.RepairScanStuck || s == libwallet.RepairRestart {
		l.Color = b.Theme.Color.Danger
	}
	rows := []layout.FlexChild{layout.Rigid(l.Layout)}
	if repairOffered(s) {
		rows = append(rows, layout.Rigid(func(gtx C) D {
			gtx.Constraints.Min.X = 0 // as wide as its text
			return layout.Inset{Top: values.MarginPadding12}.Layout(gtx, b.button.Layout)
		}))
	}
	return layout.Inset{Bottom: values.MarginPadding16}.Layout(gtx, func(gtx C) D {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx, rows...)
	})
}

// repairModal says what a repair does and asks the startup password. It can be
// closed while the repair runs; its end is then a toast.
type repairModal struct {
	*load.Load
	*cryptomaterial.Modal

	be      repairBackend
	coin    string
	changed func()

	startup               cryptomaterial.Editor
	lastStartup           string
	btnCancel, btnConfirm cryptomaterial.Button
	loader                material.LoaderStyle

	mu   sync.Mutex
	busy bool
	gone bool // closed
	err  string
	// Set off the frame, applied on it.
	startupErr string
}

// NewRepairModal is the dialog for a coin's wallet.
func NewRepairModal(l *load.Load, coin string) app.Modal {
	return newRepairModal(l, l.AssetsManager, coin, func() {})
}

func newRepairModal(l *load.Load, be repairBackend, coin string, changed func()) *repairModal {
	m := &repairModal{
		Load:       l,
		Modal:      l.Theme.ModalFloatTitle("trading_repair_modal", l.IsMobileView(), nil),
		be:         be,
		coin:       coin,
		changed:    changed,
		startup:    startupField(l.Theme),
		btnCancel:  l.Theme.OutlineButton(values.String(values.StrCancel)),
		btnConfirm: l.Theme.Button(values.String(values.StrRepairWallet)),
		loader:     material.Loader(l.Theme.Base),
	}
	m.btnCancel.Margin = layout.Inset{Right: values.MarginPadding8}
	return m
}

func (m *repairModal) OnResume() {}

// OnDismiss leaves the password alone: it can run off the frame, and an editor
// shares its text shaper with the frame.
func (m *repairModal) OnDismiss() {}

func (m *repairModal) clearStartup() {
	emptyStartup(m.Theme, &m.startup)
	m.lastStartup = ""
}

func (m *repairModal) Handle(gtx C) {
	m.mu.Lock()
	busy, gone, startupErr := m.busy, m.gone, m.startupErr
	m.startupErr = ""
	m.mu.Unlock()
	if gone {
		return
	}
	pass := m.startup.Editor.Text()
	if pass != m.lastStartup {
		m.lastStartup = pass
		m.startup.SetError("")
	}
	if startupErr != "" {
		m.startup.SetError(startupErr)
	}
	m.btnConfirm.SetEnabled(!busy && pass != "")
	m.btnCancel.Text = values.String(values.StrCancel)
	if busy { // "Cancel" would read as the repair's
		m.btnCancel.Text = values.String(values.StrClose)
	}
	if m.btnConfirm.Clicked(gtx) && !busy && pass != "" {
		m.clearStartup()
		m.repair(pass)
		return
	}
	if m.btnCancel.Clicked(gtx) || m.Modal.BackdropClicked(gtx, true) {
		m.mu.Lock()
		m.gone = true
		m.mu.Unlock()
		m.clearStartup()
		m.Dismiss()
	}
}

// repair checks the startup password and repairs the wallet, off the frame.
func (m *repairModal) repair(pass string) {
	m.mu.Lock()
	m.busy, m.err = true, ""
	m.mu.Unlock()
	go func() {
		var startupErr, line string
		var repaired bool
		err := m.be.VerifyStartupPassphrase(pass)
		if err == nil {
			repaired, err = m.be.RepairTradingWallet(m.coin, pass)
			m.changed()
		}
		switch {
		case err == nil:
		case err.Error() == utils.ErrInvalidPassphrase:
			startupErr = values.String(values.StrTradingStartupInvalid)
		default:
			line = repairErrLine(m.coin, err)
		}
		m.mu.Lock()
		gone := m.gone
		m.busy, m.err, m.startupErr = false, line, startupErr
		m.gone = gone || err == nil
		m.mu.Unlock()
		switch {
		case err == nil:
			text := values.StrWalletOpenAgain
			if repaired {
				text = values.StrWalletRepaired
			}
			m.Toast.Notify(values.StringF(text, m.coin))
			if !gone {
				m.Dismiss()
			}
		case gone: // the dialog cannot say it
			m.Toast.NotifyError(line+startupErr, true)
		}
		if w := m.ParentWindow(); w != nil {
			w.Reload()
		}
	}()
}

// repairErrLine is the line of a repair that was refused or failed: in Skarb's
// words, core's being in the log.
func repairErrLine(coin string, err error) string {
	switch {
	case errors.Is(err, libwallet.ErrTradingWalletInUse):
		return values.StringF(values.StrRepairInUse, coin)
	case errors.Is(err, libwallet.ErrTradingRepairOrders):
		return values.StringF(values.StrRepairOpenOrders, coin)
	case errors.Is(err, libwallet.ErrTradingRepairSpace):
		return values.String(values.StrRepairNoSpace)
	case errors.Is(err, libwallet.ErrTradingWalletNotLoaded):
		return values.StringF(values.StrWalletOrdersOnHold, coin)
	case errors.Is(err, libwallet.ErrTradingTurningOn), errors.Is(err, libwallet.ErrTradingNotRunning):
		return orderErrLine(err)
	}
	return values.String(values.StrRepairFailed)
}

func (m *repairModal) Layout(gtx C) D {
	m.mu.Lock()
	busy, errText := m.busy, m.err
	m.mu.Unlock()
	title := m.Theme.H6(values.StringF(values.StrRepairTitle, m.coin))
	title.Font.Weight = font.SemiBold
	w := []layout.Widget{
		title.Layout,
		m.Theme.Body1(values.String(values.StrRepairWhat)).Layout,
		m.Theme.Body1(values.StringF(values.StrRepairHowLong, repairMinutes[m.coin])).Layout,
		m.Theme.Body2(values.String(values.StrRepairBackup)).Layout,
		func(gtx C) D {
			if busy {
				gtx = gtx.Disabled()
			}
			return m.startup.Layout(gtx)
		},
	}
	if errText != "" {
		e := m.Theme.Body2(errText)
		e.Color = m.Theme.Color.Danger
		w = append(w, e.Layout)
	}
	w = append(w, func(gtx C) D {
		return layout.E.Layout(gtx, func(gtx C) D {
			second := m.btnConfirm.Layout
			if busy {
				second = m.loader.Layout
			}
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx, layout.Rigid(m.btnCancel.Layout), layout.Rigid(second))
		})
	})
	return m.Modal.Layout(gtx, w)
}
