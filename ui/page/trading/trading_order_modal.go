package trading

import (
	"errors"
	"sync"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/widget"
	"gioui.org/widget/material"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// answerWait is how long the dialog stays locked without an answer: core's
// order request ends after 2 minutes, the wallet calls before it have no limit.
const answerWait = 4 * time.Minute

// placeBackend is what the dialog asks of libwallet.
type placeBackend interface {
	VerifyStartupPassphrase(pass string) error
	TradingPlaceOrder(o libwallet.NewOrder, startupPass string, noMatch func()) (id string, err error)
}

// orderModal repeats the order and asks the startup password. What it shows is
// what it places.
type orderModal struct {
	*load.Load
	*cryptomaterial.Modal

	be       placeBackend
	terms    orderTerms
	noMatch  func()
	answered func() // runs off the frame once core returns from the order
	wait     time.Duration

	startup               cryptomaterial.Editor
	lastStartup           string
	btnCancel, btnConfirm cryptomaterial.Button
	loader                material.LoaderStyle

	mu   sync.Mutex
	busy bool // the order is out, with no answer yet
	// late: an order is out, this one or one before it, that may still go
	// through: answerWait has passed, or this one was refused for the other.
	// The dialog can then only be closed.
	late bool
	gone bool // closed
	err  string
	// Set off the frame, applied on it.
	startupErr string
}

func newOrderModal(l *load.Load, be placeBackend, t orderTerms, noMatch, answered func()) *orderModal {
	m := &orderModal{
		Load:       l,
		Modal:      l.Theme.ModalFloatTitle("trading_order_modal", l.IsMobileView(), nil),
		be:         be,
		terms:      t,
		noMatch:    noMatch,
		answered:   answered,
		wait:       answerWait,
		btnCancel:  l.Theme.OutlineButton(values.String(values.StrCancel)),
		btnConfirm: sideButton(l.Theme, t.form.Sell, values.StrConfirm),
		loader:     material.Loader(l.Theme.Base),
	}
	m.clearStartup()
	m.btnCancel.Margin = layout.Inset{Right: values.MarginPadding8}
	return m
}

func (m *orderModal) OnResume() {}

// OnDismiss leaves the password alone: it runs off the frame once an order is
// placed, and an editor shares its text shaper with the frame.
func (m *orderModal) OnDismiss() {}

// clearStartup makes the password's field anew: an emptied one gives the text
// back on an undo.
func (m *orderModal) clearStartup() {
	m.startup = m.Theme.EditorPassword(new(widget.Editor), values.String(values.StrStartupPassword))
	m.startup.Editor.SingleLine = true
	m.lastStartup = ""
}

func (m *orderModal) Handle(gtx C) {
	m.mu.Lock()
	busy, late, gone, startupErr := m.busy, m.late, m.gone, m.startupErr
	m.startupErr = ""
	m.mu.Unlock()
	if gone { // placed, and about to close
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
	m.btnConfirm.SetEnabled(!busy && !late && pass != "")
	m.btnCancel.SetEnabled(!busy || late)
	m.btnCancel.Text = values.String(values.StrCancel)
	if late { // "Cancel" would read as the order's
		m.btnCancel.Text = values.String(values.StrClose)
	}
	if m.btnConfirm.Clicked(gtx) && !busy && !late && pass != "" {
		m.clearStartup()
		m.place(pass)
		return
	}
	if (m.btnCancel.Clicked(gtx) || m.Modal.BackdropClicked(gtx, true)) && (!busy || late) {
		m.mu.Lock()
		m.gone = true
		m.mu.Unlock()
		m.clearStartup()
		m.Dismiss()
	}
}

// place checks the startup password and places the order, off the frame.
func (m *orderModal) place(pass string) {
	m.mu.Lock()
	m.busy, m.late, m.err = true, false, ""
	m.mu.Unlock()
	timer := time.AfterFunc(m.wait, func() {
		m.mu.Lock()
		if m.busy {
			m.late, m.err = true, values.String(values.StrOrderNoAnswer)
		}
		m.mu.Unlock()
		m.reload()
	})
	go func() {
		var startupErr, line string
		err := m.be.VerifyStartupPassphrase(pass)
		if err == nil {
			_, err = m.be.TradingPlaceOrder(m.terms.quote.Order, pass, m.noMatch)
			m.answered()
		}
		switch {
		case err == nil:
		case err.Error() == utils.ErrInvalidPassphrase:
			startupErr = values.String(values.StrTradingStartupInvalid)
		default:
			line = orderErrLine(err)
		}
		timer.Stop()
		m.mu.Lock()
		gone := m.gone
		m.busy, m.late, m.err = false, errors.Is(err, libwallet.ErrTradingOrderOut), line
		m.startupErr = startupErr
		m.gone = gone || err == nil
		m.mu.Unlock()
		switch {
		case !gone && err == nil:
			m.Dismiss()
		case gone && line != "": // closed unanswered: the dialog cannot say it
			m.Toast.NotifyError(line, true)
		}
		m.reload()
	}()
}

func (m *orderModal) reload() {
	if w := m.ParentWindow(); w != nil {
		w.Reload()
	}
}

// kindLabel is an order's kind and side, as "Limit buy".
func kindLabel(sell, market, immediate bool) string {
	keys := [2]string{values.StrSwapWarnLimitBuy, values.StrSwapWarnLimitSell}
	switch {
	case market:
		keys = [2]string{values.StrSwapWarnMarketBuy, values.StrSwapWarnMarketSell}
	case immediate:
		keys = [2]string{values.StrLimitBuyNow, values.StrLimitSellNow}
	}
	if sell {
		return values.String(keys[1])
	}
	return values.String(keys[0])
}

// lines are the dialog's figures.
func (t *orderTerms) lines() []orderLine {
	price := orderLine{label: values.String(values.StrPrice), value: rateText(t.quote.Order.Rate) + " " + t.quoteCoin}
	if t.form.Market {
		price.label = values.String(values.StrPriceLimit)
	}
	return append(append([]orderLine{price}, t.giveGetLines()...), t.feeLines()...)
}

func (m *orderModal) Layout(gtx C) D {
	m.mu.Lock()
	busy, late, errText := m.busy, m.late, m.err
	m.mu.Unlock()
	t := &m.terms
	title := m.Theme.H6(values.String(values.StrConfirmNewOrder))
	title.Font.Weight = font.SemiBold
	w := []layout.Widget{
		title.Layout,
		m.Theme.Body1(kindLabel(t.form.Sell, t.form.Market, t.form.Immediate) + " · " + t.base + "/" + t.quoteCoin).Layout,
	}
	for _, l := range t.lines() {
		w = append(w, layoutOrderLine(m.Theme, l))
	}
	if t.form.Market {
		w = append(w, m.Theme.Body2(values.String(values.StrMarketOrderMoves)).Layout)
	}
	w = append(w, func(gtx C) D {
		if busy || late {
			gtx = gtx.Disabled()
		}
		return m.startup.Layout(gtx)
	})
	if errText != "" {
		e := m.Theme.Body2(errText)
		e.Color = m.Theme.Color.Danger
		w = append(w, e.Layout)
	}
	w = append(w, func(gtx C) D {
		return layout.E.Layout(gtx, func(gtx C) D {
			if busy && !late {
				return m.loader.Layout(gtx)
			}
			return layout.Flex{}.Layout(gtx, layout.Rigid(m.btnCancel.Layout), layout.Rigid(m.btnConfirm.Layout))
		})
	})
	return m.Modal.Layout(gtx, w)
}
