package trading

import (
	"errors"
	"fmt"
	"image"
	"slices"
	"strconv"
	"strings"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/values"
)

const (
	// askLimit is how long a question to core holds back the next one: core's
	// request to the server ends after a minute, its wallet calls have no limit.
	askLimit = 3 * time.Minute
	// twoColumns is the width from which the form stands beside the book: two
	// columns of 340 and the space between.
	twoColumns = unit.Dp(690)
	// blockSpace is above and below what stands in place of the form.
	blockSpace = unit.Dp(80)
)

// orderBackend is what the order form asks of libwallet.
type orderBackend interface {
	TradingBondStatus() (*libwallet.BondStatus, error)
	TradingWalletsReady(m *libwallet.TradingMarket) (libwallet.WalletWait, error)
	TradingMostLots(m *libwallet.TradingMarket, f libwallet.OrderForm, side []libwallet.BookOrder) (libwallet.MostLots, error)
	TradingOrderFees(o libwallet.NewOrder) (libwallet.OrderFees, error)
	placeBackend
}

// orderForm is the Markets page's order form (screens.md step 6).
type orderForm struct {
	// The frame's alone.
	side, kind   *cryptomaterial.SegmentedControl
	price, lots  cryptomaterial.Editor
	immediate    widget.Bool
	buy, sell    cryptomaterial.Button // Create Order, by side
	bond         cryptomaterial.Button
	priceOf      string // the market and side the price is for
	lastPrice    string // the price field as last seen or set
	priceTyped   bool
	pricePending bool   // the price waits for the market's book
	input        string // what the user set, as last seen
	blocked      bool   // as last seen

	// Under the page's mu.
	reshown bool // the page was shown again since the last frame
	seq     int  // raised by a change of the form, which drops the answers to it
	most    *libwallet.MostLots
	fees    *libwallet.OrderFees // the last estimate; nil with none for the form
	feesAt  time.Time            // when it was asked for
	failed  string               // the last question's error
	ended   bool                 // the last order placed matched nothing
	orders  int                  // dialogs opened, so ended is of the last
	// The last question put to core.
	question int
	asking   bool
	askedAt  time.Time // when, or when it failed
	askedFor string
}

func newOrderForm(l *load.Load) *orderForm {
	segments := func(keys ...string) *cryptomaterial.SegmentedControl {
		return l.Theme.SegmentedControl(keys, cryptomaterial.SegmentTypeGroup)
	}
	f := &orderForm{
		side:  segments(values.StrBuy, values.StrSell),
		kind:  segments(values.StrLimit, values.StrOrderMarket),
		price: l.Theme.Editor(new(widget.Editor), values.String(values.StrPrice)),
		lots:  l.Theme.Editor(new(widget.Editor), values.String(values.StrLots)),
		buy:   sideButton(l.Theme, false, values.StrCreateOrder),
		sell:  sideButton(l.Theme, true, values.StrCreateOrder),
		bond:  l.Theme.OutlineButton(values.String(values.StrGoToBond)),
	}
	f.price.Editor.SingleLine, f.lots.Editor.SingleLine = true, true
	return f
}

// sideButton is a button in the order's colour: green to buy, red to sell.
func sideButton(th *cryptomaterial.Theme, sell bool, key string) cryptomaterial.Button {
	b := th.Button(values.String(key))
	b.Background, b.Color = sideColor(th, sell), th.Color.Black
	b.HighlightColor = cryptomaterial.GenHighlightColor(b.Background)
	return b
}

func (f *orderForm) selling() bool { return f.side.SelectedIndex() == 1 }

// values is what the user set. A price or a count that does not read is 0.
func (f *orderForm) values() libwallet.OrderForm {
	o := libwallet.OrderForm{Sell: f.selling(), Market: f.kind.SelectedIndex() == 1}
	o.Lots, _ = strconv.ParseUint(strings.TrimSpace(f.lots.Editor.Text()), 10, 64)
	if !o.Market {
		o.Price, _ = parseCoinAmount(f.price.Editor.Text())
		o.Immediate = f.immediate.Value
	}
	return o
}

// create is Create Order for the side selected.
func (f *orderForm) create() *cryptomaterial.Button {
	if f.selling() {
		return &f.sell
	}
	return &f.buy
}

func (f *orderForm) setPrice(text string) {
	f.price.Editor.SetText(text)
	f.lastPrice, f.priceTyped = text, false
}

// shownFees is the estimate the form shows, none for one its refresh has not
// replaced in time; the page's mu is held.
func (f *orderForm) shownFees() *libwallet.OrderFees {
	if f.fees == nil || !younger(f.feesAt, 2*feeAge) {
		return nil
	}
	return f.fees
}

// lowestPrice says that no order goes below the market's lowest price.
func lowestPrice(m *libwallet.TradingMarket) string {
	return values.StringF(values.StrLowestPrice, rateText(m.MinPrice)+" "+m.Quote)
}

// change drops what core answered for the form as it was; the page's mu is
// held.
func (f *orderForm) change() {
	f.seq++
	f.fees, f.most, f.failed, f.ended = nil, nil, "", false
}

// orderTerms is an order as the form shows it, and as the dialog shows and
// places it: a copy, which no later book or form reaches.
type orderTerms struct {
	base, quoteCoin string
	form            libwallet.OrderForm
	quote           libwallet.OrderQuote
	fees            libwallet.OrderFees
	usd             string
}

// handleForm runs the form's clicks and follows its fields.
func (pg *MarketsPage) handleForm(gtx C) {
	f := pg.form
	if f.bond.Clicked(gtx) {
		pg.toBond()
		return
	}
	if t := pg.followForm(f.create().Clicked(gtx) && f.create().Enabled()); t != nil {
		pg.ParentWindow().ShowModal(newOrderModal(pg.Load, pg.be, *t, pg.nothingMatched(), pg.orderAnswered))
	}
}

// followForm takes in what changed in the form's fields and around it, and
// asks core for the form's figures, one question at a time. On a click of
// Create Order it returns the order to confirm, if its fees are on the screen.
func (pg *MarketsPage) followForm(clicked bool) *orderTerms {
	f := pg.form
	pg.mu.Lock()
	defer pg.mu.Unlock()
	cur := pg.current()
	if cur == nil {
		return nil
	}
	m := *cur
	side, reshown := pg.sides[0], f.reshown
	if f.selling() {
		side = pg.sides[1]
	}
	f.reshown = false

	// The price: another market's or side's goes, one not typed is set again
	// when the page is shown again, else it stays whatever the book does.
	if of := fmt.Sprint(m.Name(), f.selling()); of != f.priceOf {
		f.priceOf, f.pricePending = of, true
		f.setPrice("")
		f.price.Hint, f.price.TitleLabel.Text = values.StringF(values.StrPriceIn, m.Quote), ""
	} else if text := f.price.Editor.Text(); text != f.lastPrice {
		f.lastPrice, f.priceTyped, f.pricePending = text, text != "", false
	}
	if reshown && !f.priceTyped {
		f.pricePending = true
		f.setPrice("")
	}
	if f.pricePending && pg.hasBook {
		f.pricePending = false
		if rate := m.FirstPrice(f.selling(), side); rate > 0 {
			f.setPrice(rateText(rate))
		}
	}

	o := f.values()
	blocked := !pg.running || !pg.blockRead || pg.block != nil
	if input := fmt.Sprint(f.priceOf, o); input != f.input || reshown || blocked != f.blocked {
		f.input, f.blocked = input, blocked
		f.change()
	}
	fieldErr := func(e *cryptomaterial.Editor, bad bool) {
		if bad {
			e.SetError(values.String(values.StrInvalidAmount))
		} else if e.HasError() {
			e.SetError("")
		}
	}
	q, ok := m.OrderQuote(o, side)
	low := m.PriceTooLow(o, q)
	ok = ok && !low && (!o.Market || pg.hasBook)
	fieldErr(&f.price, o.Price == 0 && f.lastPrice != "")
	if low {
		f.price.SetError(lowestPrice(&m))
	}
	fieldErr(&f.lots, o.Lots == 0 && f.lots.Editor.Text() != "")

	defer func() {
		f.create().SetEnabled(!blocked && ok && (f.most == nil || o.Lots <= f.most.Lots))
	}()
	if blocked || low || o.Market && !pg.hasBook {
		return nil
	}
	fees := f.shownFees()
	if clicked && ok && fees != nil && (f.most == nil || o.Lots <= f.most.Lots) {
		t := orderTerms{base: m.Base, quoteCoin: m.Quote, form: o, quote: q, fees: *fees, usd: pg.giveUSD(o, q)}
		t.quote.Order.Split = fees.Order.Split
		return &t
	}

	// A book update asks again for a market order, and for a limit one that
	// the server now counts otherwise.
	key := fmt.Sprint(f.seq, m.CountsTwice(o, side))
	if o.Market {
		key = fmt.Sprint(f.seq, pg.bookSeq)
	}
	due := key != f.askedFor || !younger(f.askedAt, feeAge) || clicked && fees == nil
	if due && (!f.asking || !younger(f.askedAt, askLimit)) && (o.Sell || o.Market || o.Price >= max(1, m.RateStep)) {
		f.question++
		f.asking, f.askedAt, f.askedFor = true, time.Now(), key
		go pg.ask(m, o, side, q.Order, ok, f.question, f.seq, f.askedAt)
	}
	return nil
}

// ask reads the most lots the form's order can have and, for lots it can have,
// the order's fees. It runs off the frame; an answer to a form changed since
// is dropped.
func (pg *MarketsPage) ask(m libwallet.TradingMarket, o libwallet.OrderForm, side []libwallet.BookOrder, ord libwallet.NewOrder, ok bool, question, seq int, asked time.Time) {
	most, err := pg.be.TradingMostLots(&m, o, side)
	gotMost := err == nil
	var fees libwallet.OrderFees
	gotFees := gotMost && ok && o.Lots <= most.Lots
	if gotFees {
		fees, err = pg.be.TradingOrderFees(ord)
		gotFees = err == nil
	}
	pg.mu.Lock()
	if f := pg.form; question == f.question {
		f.asking = false
		if seq == f.seq {
			f.most, f.fees, f.failed = nil, nil, ""
			if gotMost {
				f.most = &most
			}
			if gotFees {
				f.fees, f.feesAt = &fees, asked
			}
			if err != nil {
				f.failed = orderErrLine(err)
				f.askedAt = time.Now() // else a slow failure is asked for again at once
			}
		}
	}
	pg.mu.Unlock()
	pg.reload()
}

// nothingMatched is for the order about to be confirmed: it shows that the
// order ended so, while the form is still the one it came from, with no order
// after it.
func (pg *MarketsPage) nothingMatched() func() {
	pg.mu.Lock()
	defer pg.mu.Unlock()
	f := pg.form
	f.orders++
	seq, order := f.seq, f.orders
	f.ended = false
	return func() {
		pg.mu.Lock()
		if pg.shown && seq == f.seq && order == f.orders {
			f.ended = true
		}
		pg.mu.Unlock()
		pg.reload()
	}
}

// orderAnswered drops the form's figures once core returns from an order,
// placed or refused: either way it can have changed the wallet's coins, and a
// placed one takes from the server's limit. The next frame asks for them again,
// and until then no dialog opens. The answer to a question asked before is
// dropped with them.
func (pg *MarketsPage) orderAnswered() {
	pg.mu.Lock()
	f := pg.form
	f.most, f.fees, f.failed = nil, nil, ""
	f.question++
	f.asking, f.askedFor = false, ""
	pg.mu.Unlock()
	pg.reload()
}

// giveUSD is the USD value of what the order gives: of the quote coin on
// either side, as the VAR a sell gives is worth it at the order's price.
func (pg *MarketsPage) giveUSD(o libwallet.OrderForm, q libwallet.OrderQuote) string {
	atoms := q.Give
	if o.Sell {
		atoms = q.Get
	}
	return usdLine(atoms, pg.usdRate, pg.usdShow)
}

// orderErrLine is the line for a refusal of core's or libwallet's.
func orderErrLine(err error) string {
	switch {
	case errors.Is(err, libwallet.ErrTradingInsufficientFunds):
		return values.String(values.StrInsufficientFund)
	case errors.Is(err, libwallet.ErrTradingNoServer):
		return values.String(values.StrCannotReachServer)
	case errors.Is(err, libwallet.ErrTradingOrderOut):
		return values.String(values.StrOrderNoAnswer)
	case errors.Is(err, libwallet.ErrTradingNotRunning):
		return values.String(values.StrTradingNotRunningPage)
	}
	return errLine(err)
}

// formBlock stands in place of the form while no order can be placed.
type formBlock struct {
	title, line string
	bond        bool // with the way to the Bond page
	bar         bool // with a progress bar at percent
	percent     int
}

// readBlock reads what stands in place of the form for the market; marketErr
// is the error of the markets' read.
func (pg *MarketsPage) readBlock(m *libwallet.TradingMarket, marketErr error) *formBlock {
	st, err := pg.be.TradingBondStatus()
	if err != nil {
		return &formBlock{title: orderErrLine(err)}
	}
	wait, err := pg.be.TradingWalletsReady(m)
	if err != nil {
		return &formBlock{title: orderErrLine(err)}
	}
	return blockOf(st, marketErr, wait)
}

// blockOf is the first that applies, nil with none.
func blockOf(st *libwallet.BondStatus, marketErr error, wait libwallet.WalletWait) *formBlock {
	noTier := st.EffectiveTier < 1
	switch {
	case st.Disabled:
		return &formBlock{title: values.String(values.StrVARDEXAccountDisabled), bond: true}
	case marketErr != nil || !st.ServerKnown:
		return &formBlock{title: values.String(values.StrCannotReachServer), line: values.String(values.StrOrdersOnceReconnects)}
	case noTier && len(st.Live)+len(st.Pending) == 0:
		return &formBlock{title: values.String(values.StrPostBondToTrade), bond: true}
	case noTier && len(st.Pending) > 0:
		p := st.Pending[0]
		return &formBlock{title: values.String(values.StrBondWaiting), line: values.StringF(values.StrCountOf, p.Confs, p.Required)}
	case st.Suspended():
		return &formBlock{title: values.String(values.StrVARDEXAccountSuspended), line: values.String(values.StrExtraBondLetsTrade), bond: true}
	}
	switch wait.State {
	case libwallet.WalletSyncing:
		b := &formBlock{title: values.StringF(values.StrWalletIsSyncing, wait.Coin)}
		if wait.Percent >= 0 {
			b.line, b.bar, b.percent = fmt.Sprintf("%d%%", wait.Percent), true, wait.Percent
		}
		return b
	case libwallet.WalletSyncOff:
		return &formBlock{title: values.String(values.StrSwapWarnSyncIsOff)}
	case libwallet.WalletNotOpened:
		if !slices.Contains(repairCoins, wait.Coin) {
			return &formBlock{title: values.StringF(values.StrWalletDidNotOpen, wait.Coin)}
		}
		return &formBlock{title: values.StringF(values.StrWalletRepairOnPage, wait.Coin)}
	case libwallet.WalletNotLoaded:
		return &formBlock{title: values.StringF(values.StrWalletDidNotOpen, wait.Coin)}
	case libwallet.WalletRepairing:
		return &formBlock{title: values.StringF(values.StrWalletRepairing, wait.Coin)}
	case libwallet.WalletSwapUnsent:
		return &formBlock{title: values.StringF(values.StrWalletRepairRestart, wait.Coin)}
	}
	return nil
}

// orderLine is a figure of an order: its label, its value, its USD value and a
// small line under it.
type orderLine struct{ label, value, usd, under string }

// giveGetLines are what the order gives and gets, before fees.
func (t *orderTerms) giveGetLines() []orderLine {
	give, get := t.quoteCoin, t.base
	if t.form.Sell {
		give, get = get, give
	}
	g := orderLine{label: values.String(values.StrYouGive), value: coinAmount(t.quote.Give, give), usd: t.usd}
	r := orderLine{label: values.String(values.StrYouGet), value: coinAmount(t.quote.Get, get)}
	switch {
	case t.form.Market && t.form.Sell:
		r.label, r.value = values.String(values.StrYouGetEstimate), "≈ "+r.value
		r.under = values.StringF(values.StrAtLeastFilled, coinAmount(t.quote.GetLeast, get))
	case t.form.Market:
		g.label, g.value = values.String(values.StrYouGiveEstimate), "≈ "+g.value
		g.under = values.StringF(values.StrAtMost, coinAmount(t.quote.GiveMost, give))
		r.label, r.value = values.String(values.StrYouGetEstimate), "≈ "+r.value
	}
	return []orderLine{g, r}
}

// feeLines are the order's estimated fees, each in the coin that pays it.
func (t *orderTerms) feeLines() []orderLine {
	swap, redeem := t.quoteCoin, t.base
	if t.form.Sell {
		swap, redeem = redeem, swap
	}
	var high string
	if t.fees.SwapHigh > t.fees.Swap {
		high = values.StringF(values.StrSwapFeeHigh, coinAmount(t.fees.SwapHigh, swap))
	}
	return []orderLine{
		{label: values.String(values.StrEstSwapFee), value: coinAmount(t.fees.Swap, swap), under: high},
		{label: values.String(values.StrEstRedeemFee), value: coinAmount(t.fees.Redeem, redeem)},
	}
}

// layoutOrderLine draws the label at the left, the figures at the right, the
// small line under both, as it can be long.
func layoutOrderLine(th *cryptomaterial.Theme, l orderLine) layout.Widget {
	return func(gtx C) D {
		small := func(line string) layout.FlexChild {
			c := th.Caption(line)
			c.Color, c.Alignment = th.Color.GrayText2, text.End
			return layout.Rigid(func(gtx C) D {
				if line == "" {
					return D{}
				}
				return c.Layout(gtx)
			})
		}
		return layout.Flex{Axis: layout.Vertical, Alignment: layout.End}.Layout(gtx,
			layout.Rigid(func(gtx C) D {
				return layout.Flex{}.Layout(gtx,
					layout.Flexed(1, th.Body2(l.label).Layout),
					layout.Rigid(func(gtx C) D {
						return layout.Flex{Axis: layout.Vertical, Alignment: layout.End}.Layout(gtx,
							layout.Rigid(th.Body2(l.value).Layout), small(l.usd))
					}),
				)
			}),
			small(l.under),
		)
	}
}

// wrapRow lays the widgets out in a row, going on under it when they do not
// fit.
func wrapRow(ws ...layout.Widget) layout.Widget {
	return func(gtx C) D {
		gap, width := gtx.Dp(values.MarginPadding8), gtx.Constraints.Max.X
		gtx.Constraints.Min = image.Point{}
		var at, size image.Point // where the next goes; what all take
		for _, w := range ws {
			m := op.Record(gtx.Ops)
			dims := w(gtx)
			call := m.Stop()
			if at.X > 0 && at.X+dims.Size.X > width {
				at = image.Pt(0, size.Y+gap)
			}
			off := op.Offset(at).Push(gtx.Ops)
			call.Add(gtx.Ops)
			off.Pop()
			size.X, size.Y = max(size.X, at.X+dims.Size.X), max(size.Y, at.Y+dims.Size.Y)
			at.X += dims.Size.X + gap
		}
		return D{Size: size}
	}
}

// widthOf is the width the widget takes with room to spare. The widget must
// not take input, as it is laid out once more to be drawn.
func widthOf(gtx C, w layout.Widget) int {
	gtx.Constraints = layout.Constraints{Max: image.Pt(1<<20, 1<<20)}
	m := op.Record(gtx.Ops)
	dims := w(gtx)
	m.Stop()
	return dims.Size.X
}

// orderRow puts the form beside the book where both fit, else over it.
func (pg *MarketsPage) orderRow(form, book layout.Widget) layout.Widget {
	return func(gtx C) D {
		if gtx.Constraints.Max.X >= gtx.Dp(twoColumns) {
			return layout.Flex{}.Layout(gtx,
				layout.Flexed(1, form),
				layout.Rigid(layout.Spacer{Width: values.MarginPadding10}.Layout),
				layout.Flexed(1, book),
			)
		}
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			layout.Rigid(form),
			layout.Rigid(layout.Spacer{Height: values.MarginPadding10}.Layout),
			layout.Rigid(book),
		)
	}
}

// formCard is the order form of the market shown, or what stands in its place.
func (pg *MarketsPage) formCard(m *libwallet.TradingMarket) layout.Widget {
	pg.mu.Lock()
	defer pg.mu.Unlock()
	f, th := pg.form, pg.Theme
	var rows []layout.FlexChild
	add := func(w layout.Widget) {
		rows = append(rows, layout.Rigid(func(gtx C) D {
			return layout.Inset{Bottom: values.MarginPadding12}.Layout(gtx, w)
		}))
	}
	line := func(text string, danger bool) {
		l := th.Body2(text)
		l.Color = th.Color.GrayText2
		if danger {
			l.Color = th.Color.Danger
		}
		add(l.Layout)
	}
	card := func(gtx C) D { return pg.card(gtx, rows...) }
	if !pg.blockRead {
		return card
	}
	if b := pg.block; b != nil {
		center := func(w layout.Widget) {
			add(func(gtx C) D {
				gtx.Constraints.Min.X = gtx.Constraints.Max.X
				return layout.N.Layout(gtx, w)
			})
		}
		title, sub := th.Body1(b.title), th.Body2(b.line)
		title.Font.Weight = font.SemiBold
		title.Alignment, sub.Alignment = text.Middle, text.Middle
		add(layout.Spacer{Height: blockSpace}.Layout)
		center(title.Layout)
		if b.line != "" {
			center(sub.Layout)
		}
		if b.bar {
			add(th.ProgressBar(b.percent).Layout)
		}
		if b.bond {
			center(f.bond.Layout)
		}
		add(layout.Spacer{Height: blockSpace}.Layout)
		return card
	}

	o, side := f.values(), pg.sides[0]
	if o.Sell {
		side = pg.sides[1]
	}
	q, ok := m.OrderQuote(o, side)
	low := m.PriceTooLow(o, q)
	ok = ok && !low && (!o.Market || pg.hasBook)
	t := orderTerms{base: m.Base, quoteCoin: m.Quote, form: o, quote: q, usd: pg.giveUSD(o, q)}

	add(wrapRow(f.side.GroupTileLayout, f.kind.GroupTileLayout))
	if !o.Market {
		add(f.price.Layout)
	}
	add(f.lots.Layout)
	var most string
	if f.most != nil {
		key := values.StrMaxBuyLots
		if o.Sell {
			key = values.StrMaxSellLots
		}
		most = values.StringF(key, f.most.Lots)
	}
	add(func(gtx C) D {
		return layout.Flex{}.Layout(gtx,
			layout.Flexed(1, th.Body2(values.StringF(values.StrOneLot, coinAmount(m.LotSize, m.Base))).Layout),
			layout.Rigid(th.Body2(most).Layout))
	})
	if f.most != nil && f.most.ByVARDEX {
		line(values.StringF(values.StrVARDEXAllowsLots, f.most.Lots), false)
	}
	if q.Short && pg.hasBook {
		key := values.StrLotsOnOffer
		if o.Sell {
			key = values.StrLotsBidFor
		}
		line(values.StringF(key, q.OnOffer), true)
	}
	if low && o.Market && pg.hasBook { // a limit order's price field says it
		line(lowestPrice(m), true)
	}
	if !o.Market {
		add(th.CheckBox(&f.immediate, values.String(values.StrImmediate)).Layout)
		line(values.String(values.StrImmediateInfo), false)
		if !o.Immediate {
			line(values.String(values.StrLimitOrderInfo), false)
		}
	}
	if ok {
		for _, l := range t.giveGetLines() {
			add(layoutOrderLine(th, l))
		}
		if fees := f.shownFees(); fees != nil {
			t.fees = *fees
			for _, l := range t.feeLines() {
				add(layoutOrderLine(th, l))
			}
		}
	}
	if f.failed != "" {
		line(f.failed, true)
	}
	add(f.create().Layout)
	if f.ended {
		line(values.String(values.StrNothingMatched), false)
	}
	return func(gtx C) D {
		dims := card(gtx)
		if f.values() != o { // a click on a field takes effect as it is drawn
			gtx.Execute(op.InvalidateCmd{})
		}
		return dims
	}
}
