package trading

import (
	"errors"
	"image/color"
	"strings"
	"sync"
	"time"

	"gioui.org/font"
	"gioui.org/layout"
	"gioui.org/widget"

	"github.com/monetarium/skarb-wallet/app"
	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/ui/cryptomaterial"
	"github.com/monetarium/skarb-wallet/ui/load"
	"github.com/monetarium/skarb-wallet/ui/values"
)

// OrdersPageID is the Orders page's ID.
const OrdersPageID = "TradingOrders"

// pastAge is how old History gets before it is read again: core reads all of
// it from its database.
const pastAge = time.Minute

// ordersBackend is what the page asks of libwallet; the AssetsManager.
type ordersBackend interface {
	TradingRunning() bool
	TradingUnloadedCoins() []string
	TradingOpenOrders() ([]libwallet.TradingOrder, error)
	TradingPastOrders() ([]libwallet.TradingOrder, error)
	TradingOrderNotes(id string) (libwallet.OrderNotes, error)
	WatchTradingOrderNotes(id string, changed func()) (stop func(), err error)
	TradingCancelOrder(id string) error
	repairBackend
}

// OrdersPage is the user's open orders and their history, each opening into
// its matches (screens.md step 7).
type OrdersPage struct {
	*app.GenericPageModal
	*load.Load
	readLoop
	be     ordersBackend
	chrome *chrome
	list   *widget.List
	tab    *cryptomaterial.SegmentedControl
	// The frame's alone, by order ID.
	rows    map[string]*cryptomaterial.Clickable
	cancels map[string]*cryptomaterial.Button
	repairs map[string]*repairBlock // by coin

	reads      sync.Mutex // one read at a time, so an older one never lands last
	mu         sync.Mutex
	history    bool // the tab shown
	running    bool
	err        error
	open, past []libwallet.TradingOrder
	unloaded   []string                          // coins whose wallet did not load, with orders neither list runs
	repair     map[string]libwallet.WalletRepair // by coin
	openRead   bool                              // open was read, so none means none
	pastRead   time.Time                         // when past was read
	pastFor    string                            // the open orders then, by ID
	canceling  map[string]bool
	cancelErr  string
	// opened is the ID of the order opened into its matches, "" with none;
	// notes are those core stored on it, stopNotes ends their feed.
	opened    string
	notes     libwallet.OrderNotes
	notesSeq  int // raised as another order is opened or none
	stopNotes func()
}

// NewOrdersPage opens the Orders page.
func NewOrdersPage(l *load.Load) *OrdersPage { return newOrdersPage(l, l.AssetsManager) }

func newOrdersPage(l *load.Load, be ordersBackend) *OrdersPage {
	repairs := make(map[string]*repairBlock)
	for _, coin := range repairCoins {
		repairs[coin] = newRepairBlock(l, be, coin)
	}
	return &OrdersPage{
		GenericPageModal: app.NewGenericPageModal(OrdersPageID),
		Load:             l,
		readLoop:         newReadLoop(),
		be:               be,
		chrome:           newChrome(l),
		list:             &widget.List{List: layout.List{Axis: layout.Vertical}},
		tab:              l.Theme.SegmentedControl([]string{values.StrOpenOrdersTab, values.StrHistory}, cryptomaterial.SegmentTypeGroup),
		rows:             make(map[string]*cryptomaterial.Clickable),
		cancels:          make(map[string]*cryptomaterial.Button),
		repairs:          repairs,
		running:          be.TradingRunning(),
		canceling:        make(map[string]bool),
	}
}

// OnNavigatedTo starts reading core while the page shows.
func (pg *OrdersPage) OnNavigatedTo() { pg.show() }

func (pg *OrdersPage) show() {
	pg.start(pg.refresh)
	pg.mu.Lock()
	id := pg.opened
	pg.mu.Unlock()
	pg.openOrder(id) // its notes' feed ended with the page's leaving
}

// OnNavigatedFrom stops the reads and the opened order's notes.
func (pg *OrdersPage) OnNavigatedFrom() {
	pg.stop()
	pg.mu.Lock()
	pg.dropNotes()
	pg.mu.Unlock()
}

// refresh reads the open orders, and History while it shows: at first, when
// an open order is gone or new, and every pastAge.
func (pg *OrdersPage) refresh() {
	pg.reads.Lock()
	defer pg.reads.Unlock()
	running := pg.be.TradingRunning()
	var open, past []libwallet.TradingOrder
	var err error
	if running {
		open, err = pg.be.TradingOpenOrders()
	}
	var ids strings.Builder
	for i := range open {
		ids.WriteString(open[i].ID)
	}
	pg.mu.Lock()
	readPast := running && err == nil && pg.history && (ids.String() != pg.pastFor || !younger(pg.pastRead, pastAge))
	pg.mu.Unlock()
	if readPast {
		past, err = pg.be.TradingPastOrders()
	}
	repair := make(map[string]libwallet.WalletRepair)
	if running {
		for _, coin := range repairCoins {
			repair[coin] = pg.be.TradingWalletRepair(coin)
		}
	}
	pg.mu.Lock()
	pg.unloaded, pg.repair = pg.be.TradingUnloadedCoins(), repair
	pg.running, pg.err = running && !errors.Is(err, libwallet.ErrTradingNotRunning), err
	if err == nil { // a failed read keeps the last ones under its error
		pg.open, pg.openRead = open, true
		if readPast {
			pg.past, pg.pastFor, pg.pastRead = past, ids.String(), time.Now()
		}
	}
	pg.mu.Unlock()
	pg.reload()
}

func (pg *OrdersPage) reload() {
	if w := pg.ParentWindow(); w != nil {
		w.Reload()
	}
}

// dropNotes ends the opened order's notes; pg.mu held.
func (pg *OrdersPage) dropNotes() {
	pg.notesSeq++
	if pg.stopNotes != nil {
		pg.stopNotes()
		pg.stopNotes = nil
	}
}

// openOrder opens an order into its matches, "" for none, and reads its notes:
// now, and on each new one. Off the frame, as core sorts all it has.
func (pg *OrdersPage) openOrder(id string) {
	pg.mu.Lock()
	pg.dropNotes()
	if id != pg.opened {
		pg.opened, pg.notes = id, nil
	}
	seq := pg.notesSeq
	pg.mu.Unlock()
	if id == "" {
		return
	}
	read := func() {
		notes, err := pg.be.TradingOrderNotes(id)
		pg.mu.Lock()
		if seq == pg.notesSeq {
			if err != nil {
				pg.err = err
			} else {
				pg.notes = notes
			}
		}
		pg.mu.Unlock()
		pg.reload()
	}
	go func() {
		stop, err := pg.be.WatchTradingOrderNotes(id, read) // before the read, not to miss one
		if err != nil {
			return // not running, which the reads show
		}
		pg.mu.Lock()
		stale := seq != pg.notesSeq
		if !stale {
			pg.stopNotes = stop
		}
		pg.mu.Unlock()
		if stale {
			stop()
			return
		}
		read()
	}()
}

// cancelOrder asks for the order's cancel once; its button is off until core
// has answered and the order was read again.
func (pg *OrdersPage) cancelOrder(id string) {
	pg.mu.Lock()
	if pg.canceling[id] {
		pg.mu.Unlock()
		return
	}
	pg.canceling[id], pg.cancelErr = true, ""
	pg.mu.Unlock()
	go func() {
		err := pg.be.TradingCancelOrder(id)
		pg.refresh()
		pg.mu.Lock()
		delete(pg.canceling, id)
		if err != nil {
			pg.cancelErr = orderErrLine(err)
		}
		pg.mu.Unlock()
		pg.reload()
	}()
}

// HandleUserInteractions runs the page's clicks.
func (pg *OrdersPage) HandleUserInteractions(gtx C) {
	pg.mu.Lock()
	history := pg.tab.SelectedIndex() == 1
	changed := history != pg.history
	if changed {
		pg.history, pg.cancelErr = history, ""
		pg.pastRead = time.Time{}
	}
	orders, opened, repair := pg.shownOrders(), pg.opened, pg.repair
	pg.mu.Unlock()
	for _, coin := range repairCoins {
		pg.repairs[coin].handle(gtx, pg.ParentWindow(), repair[coin], pg.refreshSoon)
	}
	if changed {
		pg.openOrder("")
		pg.refreshSoon()
		return
	}
	for i := range orders {
		o := &orders[i]
		if pg.cancelButton(o.ID).Clicked(gtx) && o.Cancelable() {
			pg.cancelOrder(o.ID)
		}
		if pg.rowClick(o.ID).Clicked(gtx) {
			if o.ID == opened {
				pg.openOrder("")
			} else {
				pg.openOrder(o.ID)
			}
		}
	}
}

// shownOrders are those of the tab; pg.mu held.
func (pg *OrdersPage) shownOrders() []libwallet.TradingOrder {
	if pg.history {
		return pg.past
	}
	return pg.open
}

// emptyText is the key of the tab's line for no orders, empty before they were
// read; pg.mu held.
func (pg *OrdersPage) emptyText() string {
	switch {
	case pg.history && !pg.pastRead.IsZero():
		return values.StrNoPastOrders
	case !pg.history && pg.openRead:
		return values.StrNoOpenOrders
	}
	return ""
}

func (pg *OrdersPage) rowClick(id string) *cryptomaterial.Clickable {
	if pg.rows[id] == nil {
		pg.rows[id] = pg.Theme.NewClickable(true)
	}
	return pg.rows[id]
}

func (pg *OrdersPage) cancelButton(id string) *cryptomaterial.Button {
	if pg.cancels[id] == nil {
		b := pg.Theme.OutlineButton(values.String(values.StrCancel))
		b.Inset = layout.UniformInset(values.MarginPadding4)
		b.TextSize = values.TextSize14
		pg.cancels[id] = &b
	}
	return pg.cancels[id]
}

// statusText is an order's status, with "Settling" while a match is active.
func statusText(o *libwallet.TradingOrder) string {
	settling := values.String(values.StrOrderSettling)
	if o.Status == libwallet.OrderExecuted && o.Settling {
		return settling
	}
	s := values.String(map[libwallet.OrderStatus]string{
		libwallet.OrderPending:   values.StrPending,
		libwallet.OrderBooked:    values.StrBooked,
		libwallet.OrderCanceling: values.StrOrderCanceling,
		libwallet.OrderExecuted:  values.StrExecuted,
		libwallet.OrderNoMatch:   values.StrOrderNoMatch,
		libwallet.OrderCanceled:  values.StrOrderCanceled,
		libwallet.OrderRevoked:   values.StrRevoked,
	}[o.Status])
	if o.Settling {
		s += " / " + settling
	}
	return s
}

// ageText is how long ago an order was placed.
func ageText(d time.Duration) string {
	m := max(0, int(d.Minutes()))
	switch {
	case m < 60:
		return values.StringF(values.StrAgeMinutes, m)
	case m < 24*60:
		return values.StringF(values.StrAgeHours, m/60, m%60)
	}
	return values.StringF(values.StrAgeDays, m/60/24, m/60%24)
}

// orderCells are an order's row, by column.
func orderCells(o *libwallet.TradingOrder, now time.Time) []string {
	return []string{
		kindLabel(o.Sell, false, o.Immediate),
		o.Base + "/" + o.Quote,
		ageText(now.Sub(o.Placed)),
		rateText(o.Rate) + " " + o.Quote,
		coinAmount(o.Qty, o.Base),
		decimalSeparator(o.Filled) + "%",
		decimalSeparator(o.Settled) + "%",
		statusText(o),
	}
}

// orderColumns are the columns' shares of the width, the cancel button's last.
var orderColumns = []float32{1.4, 0.8, 0.9, 1.4, 1, 0.9, 0.8, 1.3, 1}

// orderHeads are the columns' names; the cancel button's has none.
var orderHeads = []string{values.StrType, values.StrPair, values.StrAge, values.StrPrice, values.StrOrderQuantity,
	values.StrFilled, values.StrSettled, values.StrStatus}

// orderWords are the texts whose words each column has to hold unbroken, past
// its name.
func orderWords() [][]string {
	words := make([][]string, len(orderColumns))
	for i, key := range orderHeads {
		words[i] = []string{values.String(key)}
	}
	for _, sell := range []bool{false, true} {
		words[0] = append(words[0], kindLabel(sell, false, true))
	}
	words[1] = append(words[1], "VAR/ BTC LTC") // a pair wraps at its slash
	words[2] = append(words[2], ageText(23*time.Hour+59*time.Minute), ageText(999*24*time.Hour+23*time.Hour))
	words[3] = append(words[3], rateText(0))
	words[5], words[6] = append(words[5], "100.0%"), append(words[6], "100.0%")
	for s := libwallet.OrderPending; s <= libwallet.OrderRevoked; s++ {
		words[7] = append(words[7], statusText(&libwallet.TradingOrder{Status: s, Settling: true}))
	}
	words[8] = []string{values.String(values.StrCancel)}
	return words
}

// columnWidths shares the width out, each column getting no less than its
// least while the leasts fit.
func columnWidths(width int, shares []float32, least []int) []int {
	widths := make([]int, len(shares))
	for {
		left, sum := width, float32(0)
		for i, w := range widths {
			if left -= w; w == 0 {
				sum += shares[i]
			}
		}
		short := false
		for i, w := range widths {
			if w == 0 && float32(max(left, 0))*shares[i]/sum < float32(least[i]) {
				widths[i], short = least[i], true
			}
		}
		if short {
			continue
		}
		for i, w := range widths {
			if w == 0 {
				widths[i] = int(float32(max(left, 0)) * shares[i] / sum)
			}
		}
		return widths
	}
}

// stateText is a match's state in words; coin is that of the user's swap. A
// state that asks something of the user is told by warn.
func stateText(s libwallet.MatchState, coin string) (text string, warn bool) {
	switch s {
	case libwallet.MatchRefundNotConfirmed:
		return values.StringF(values.StrNoteRefundNotConfirmed, coin), true
	case libwallet.MatchSwapRefunded:
		return values.String(values.StrNoteSwapRefunded), true
	}
	return values.String(map[libwallet.MatchState]string{
		libwallet.MatchMatched:         values.StrMatched,
		libwallet.MatchYourSwap:        values.StrYourSwapSent,
		libwallet.MatchTheirSwap:       values.StrTheirSwapSent,
		libwallet.MatchTheyRedeemed:    values.StrTheyRedeemed,
		libwallet.MatchYouRedeemed:     values.StrYouRedeemed,
		libwallet.MatchComplete:        values.StrMatchComplete,
		libwallet.MatchRedeemConfirmed: values.StrRedeemConfirmed,
		libwallet.MatchRefundSent:      values.StrSwapWarnRefundSent,
		libwallet.MatchRefunded:        values.StrMatchRefunded,
		libwallet.MatchRevoked:         values.StrRevoked,
	}[s]), false
}

// matchPath are the states a match of the side goes through when all goes
// well; a maker is seldom told of the taker's redeem, so "Complete" is among
// them only once that is on record.
func matchPath(m *libwallet.TradingMatch) []libwallet.MatchState {
	if !m.Maker {
		return []libwallet.MatchState{libwallet.MatchMatched, libwallet.MatchTheirSwap, libwallet.MatchYourSwap,
			libwallet.MatchTheyRedeemed, libwallet.MatchYouRedeemed, libwallet.MatchRedeemConfirmed}
	}
	path := []libwallet.MatchState{libwallet.MatchMatched, libwallet.MatchYourSwap, libwallet.MatchTheirSwap, libwallet.MatchYouRedeemed}
	if m.CounterRedeem != "" {
		path = append(path, libwallet.MatchComplete)
	}
	return append(path, libwallet.MatchRedeemConfirmed)
}

// noteText is the line of a topic on an order; coin is that of the user's swap.
func noteText(topic libwallet.OrderTopic, coin string) string {
	switch topic {
	case libwallet.NoteSwapSpent:
		return values.StringF(values.StrNoteSwapSpent, coin)
	case libwallet.MatchSwapUnsent:
		return values.StringF(values.StrNoteSwapUnsent, coin)
	}
	return values.String(map[libwallet.OrderTopic]string{
		libwallet.NoteRefundFailure:      values.StrNoteRefundFailure,
		libwallet.NoteAuditRefused:       values.StrNoteAuditRefused,
		libwallet.NoteMatchRefused:       values.StrNoteMatchRefused,
		libwallet.NoteRedemptionError:    values.StrNoteRedemptionError,
		libwallet.NoteSwapSendError:      values.StrNoteSwapSendError,
		libwallet.NoteMatchRecoveryError: values.StrNoteMatchRecoveryError,
	}[topic])
}

// swapCoin is the coin of the user's swap.
func swapCoin(o *libwallet.TradingOrder) string {
	if o.Sell {
		return o.Base
	}
	return o.Quote
}

// matchFacts are a match's figures, its two times while they apply.
func matchFacts(o *libwallet.TradingOrder, m *libwallet.TradingMatch, now time.Time) [][2]string {
	role := values.StrTaker
	if m.Maker {
		role = values.StrMaker
	}
	facts := [][2]string{
		{values.String(values.StrMatchRole), values.String(role)},
		{values.String(values.StrOrderQuantity), coinAmount(m.Qty, o.Base)},
		{values.String(values.StrRate), rateText(m.Rate) + " " + o.Quote},
	}
	redeemBy, refundFrom := m.Times(now)
	for _, t := range []struct {
		key string
		at  time.Time
	}{{values.StrRedeemBy, redeemBy}, {values.StrYourRefundFrom, refundFrom}} {
		if !t.at.IsZero() {
			facts = append(facts, [2]string{values.String(t.key), t.at.Local().Format("2006-01-02 15:04")})
		}
	}
	return facts
}

// matchTxs are a match's transactions, a dash for one not on record.
func matchTxs(m *libwallet.TradingMatch) [][2]string {
	var txs [][2]string
	for _, tx := range [][2]string{
		{values.StrYourSwap, m.Swap}, {values.StrTheirSwap, m.CounterSwap},
		{values.StrYourRedeem, m.Redeem}, {values.StrTheirRedeem, m.CounterRedeem},
		{values.StrSwapRefund, m.Refund},
	} {
		if tx[1] == "" {
			tx[1] = noFigure
		}
		txs = append(txs, [2]string{values.String(tx[0]), tx[1]})
	}
	return txs
}

// Layout draws the page.
func (pg *OrdersPage) Layout(gtx C) D {
	// Home passes a page over this one on to its OnNavigatedFrom, not its
	// return.
	if pg.cancel == nil {
		pg.show()
	}
	pg.mu.Lock()
	running, opened, notes := pg.running, pg.opened, pg.notes
	orders, empty, unloaded, repair := pg.shownOrders(), pg.emptyText(), pg.unloaded, pg.repair
	failed := pg.cancelErr
	if pg.err != nil {
		failed = orderErrLine(pg.err)
	}
	canceling := make(map[string]bool, len(pg.canceling))
	for id := range pg.canceling {
		canceling[id] = true
	}
	pg.mu.Unlock()
	now := time.Now()
	return layout.UniformInset(values.MarginPadding24).Layout(gtx, func(gtx C) D {
		return pg.chrome.layout(gtx, pg.ParentWindow(), running, func(gtx C) D {
			var widths []int // of the columns, by the list's own width
			rows := []layout.Widget{pg.tab.GroupTileLayout}
			if failed != "" {
				l := pg.Theme.Body2(failed)
				l.Color = pg.Theme.Color.Danger
				rows = append(rows, l.Layout)
			}
			for _, coin := range unloaded {
				rows = append(rows, pg.onHoldLine(coin, repair[coin]))
			}
			for _, coin := range repairCoins {
				if s := repair[coin]; s != libwallet.RepairNone {
					rows = append(rows, func(gtx C) D { return pg.repairs[coin].layout(gtx, s) })
				}
			}
			if len(orders) > 0 {
				rows = append(rows, func(gtx C) D { return pg.header(gtx, widths) })
			} else if empty != "" {
				rows = append(rows, pg.Theme.Body1(values.String(empty)).Layout)
			}
			head := len(rows)
			return cryptomaterial.LinearLayout{
				Width:      cryptomaterial.MatchParent,
				Height:     cryptomaterial.WrapContent,
				Background: pg.Theme.Color.Surface,
				Padding:    layout.UniformInset(values.MarginPadding16),
				Border:     cryptomaterial.Border{Radius: cryptomaterial.Radius(14)},
			}.Layout2(gtx, func(gtx C) D {
				return pg.Theme.List(pg.list).Layout(gtx, head+len(orders), func(gtx C, i int) D {
					if widths == nil {
						widths = pg.columns(gtx)
					}
					return layout.Inset{Bottom: values.MarginPadding8}.Layout(gtx, func(gtx C) D {
						if i < head {
							return rows[i](gtx)
						}
						o := &orders[i-head]
						parts := []layout.FlexChild{layout.Rigid(func(gtx C) D { return pg.layoutOrder(gtx, widths, o, now, canceling[o.ID]) })}
						// In any other state the wallet opened since the orders' read.
						if s := repair[o.OnHold]; o.OnHold != "" && (s == libwallet.RepairNone || s == libwallet.RepairNotOpened) {
							parts = append(parts, layout.Rigid(pg.onHoldLine(o.OnHold, repair[o.OnHold])))
						}
						if o.ID == opened {
							parts = append(parts, layout.Rigid(func(gtx C) D { return pg.layoutOpened(gtx, o, notes, now) }))
						}
						return layout.Flex{Axis: layout.Vertical}.Layout(gtx, parts...)
					})
				})
			})
		})
	})
}

// onHoldLine says that the coin's wallet did not open and its orders wait.
func (pg *OrdersPage) onHoldLine(coin string, repair libwallet.WalletRepair) layout.Widget {
	text := values.StrWalletOrdersOnHold
	if repair == libwallet.RepairNotOpened {
		text = values.StrWalletToRepair
	}
	l := pg.Theme.Body2(values.StringF(text, coin))
	l.Color = pg.Theme.Color.Danger
	return l.Layout
}

// columns are the columns' widths in the window as it is. Where the words of
// all do not fit, the last ones are left out, the status always with the cancel
// button: layoutOrder draws those under the row.
func (pg *OrdersPage) columns(gtx C) []int {
	words := orderWords()
	least := make([]int, len(words))
	for i, texts := range words {
		for _, word := range strings.Fields(strings.Join(texts, " ")) {
			l := pg.Theme.Body2(word)
			if i == 0 {
				l.Font.Weight = font.SemiBold
			}
			least[i] = max(least[i], widthOf(gtx, l.Layout)+gtx.Dp(values.MarginPadding8))
		}
	}
	n, sum := len(least), 0
	for _, w := range least {
		sum += w
	}
	for sum > gtx.Constraints.Max.X && n > 1 {
		if n--; n == len(orderHeads) {
			sum -= least[n]
			n--
		}
		sum -= least[n]
	}
	return columnWidths(gtx.Constraints.Max.X, orderColumns[:n], least[:n])
}

// cells lays texts out in the columns' widths, those that have a column.
func (pg *OrdersPage) cells(gtx C, widths []int, texts []string, style func(i int, l *cryptomaterial.Label)) D {
	texts = texts[:min(len(texts), len(widths))]
	children := make([]layout.FlexChild, len(texts))
	for i, text := range texts {
		l := pg.Theme.Body2(text)
		style(i, &l)
		children[i] = layout.Rigid(func(gtx C) D {
			gtx.Constraints.Min.X, gtx.Constraints.Max.X = widths[i], widths[i]
			return layout.Inset{Right: values.MarginPadding8}.Layout(gtx, l.Layout)
		})
	}
	return layout.Flex{Alignment: layout.Middle}.Layout(gtx, children...)
}

func (pg *OrdersPage) header(gtx C, widths []int) D {
	texts := make([]string, len(orderHeads))
	for i, key := range orderHeads {
		texts[i] = values.String(key)
	}
	return pg.cells(gtx, widths, texts, func(_ int, l *cryptomaterial.Label) { l.Color = pg.Theme.Color.GrayText2 })
}

func (pg *OrdersPage) layoutOrder(gtx C, widths []int, o *libwallet.TradingOrder, now time.Time, canceling bool) D {
	texts := orderCells(o, now)
	cancel := func(gtx C) D {
		if !o.Cancelable() {
			return D{}
		}
		b := pg.cancelButton(o.ID)
		b.SetEnabled(!canceling)
		return b.Layout(gtx)
	}
	row, rest := layout.Flex{Alignment: layout.Middle}, func(gtx C) D {
		gtx.Constraints.Min.X, gtx.Constraints.Max.X = widths[len(widths)-1], widths[len(widths)-1]
		return cancel(gtx)
	}
	if n := len(widths); n < len(texts) { // under the row, the status last and without its name
		var under []string
		for i := n; i < len(texts)-1; i++ {
			under = append(under, values.String(orderHeads[i])+" "+texts[i])
		}
		under = append(under, texts[len(texts)-1])
		row, rest = layout.Flex{Axis: layout.Vertical}, func(gtx C) D {
			return layout.Flex{Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, pg.Theme.Body2(strings.Join(under, " · ")).Layout),
				layout.Rigid(cancel))
		}
	}
	return row.Layout(gtx,
		layout.Rigid(func(gtx C) D {
			return pg.rowClick(o.ID).Layout(gtx, func(gtx C) D {
				return layout.Inset{Top: values.MarginPadding8, Bottom: values.MarginPadding8}.Layout(gtx, func(gtx C) D {
					return pg.cells(gtx, widths, texts, func(i int, l *cryptomaterial.Label) {
						if i == 0 {
							l.Color = sideColor(pg.Theme, o.Sell)
							l.Font.Weight = font.SemiBold
						}
					})
				})
			})
		}),
		layout.Rigid(rest),
	)
}

func sideColor(th *cryptomaterial.Theme, sell bool) color.NRGBA {
	if sell {
		return th.Color.Danger
	}
	return th.Color.Success
}

// layoutOpened draws the opened order's lines and its matches.
func (pg *OrdersPage) layoutOpened(gtx C, o *libwallet.TradingOrder, notes libwallet.OrderNotes, now time.Time) D {
	var rows []layout.FlexChild
	add := func(w layout.Widget) {
		rows = append(rows, layout.Rigid(func(gtx C) D {
			return layout.Inset{Bottom: values.MarginPadding12}.Layout(gtx, w)
		}))
	}
	coin := swapCoin(o)
	for _, topic := range o.Lines(notes, now) {
		l := pg.Theme.Body2(noteText(topic, coin))
		l.Color = pg.Theme.Color.Danger
		add(l.Layout)
	}
	for i := range o.Matches {
		m := &o.Matches[i]
		head := pg.Theme.Caption(values.StringF(values.StrMatchOf, i+1, len(o.Matches)))
		head.Font.Weight = font.SemiBold
		add(head.Layout)
		add(func(gtx C) D {
			var facts []layout.FlexChild
			for _, f := range matchFacts(o, m, now) {
				label := pg.Theme.Caption(f[0])
				label.Color = pg.Theme.Color.GrayText2
				facts = append(facts, layout.Flexed(1, func(gtx C) D {
					return layout.Flex{Axis: layout.Vertical}.Layout(gtx, layout.Rigid(label.Layout), layout.Rigid(pg.Theme.Body2(f[1]).Layout))
				}))
			}
			return layout.Flex{}.Layout(gtx, facts...)
		})
		add(pg.matchState(m, notes, coin))
		for _, tx := range matchTxs(m) {
			rows = append(rows, layout.Rigid(func(gtx C) D {
				label := pg.Theme.Body2(tx[0])
				label.Color = pg.Theme.Color.GrayText2
				return layout.Flex{}.Layout(gtx, layout.Flexed(1, label.Layout), layout.Flexed(3, pg.Theme.Body2(tx[1]).Layout))
			}))
		}
		rows = append(rows, layout.Rigid(layout.Spacer{Height: values.MarginPadding12}.Layout))
	}
	return cryptomaterial.LinearLayout{
		Width:       cryptomaterial.MatchParent,
		Height:      cryptomaterial.WrapContent,
		Orientation: layout.Vertical,
		Background:  pg.Theme.Color.Gray4,
		Padding:     layout.UniformInset(values.MarginPadding16),
	}.Layout(gtx, rows...)
}

// matchState draws the match's state: where it stands on its path, or alone
// when it left it.
func (pg *OrdersPage) matchState(m *libwallet.TradingMatch, notes libwallet.OrderNotes, coin string) layout.Widget {
	state := m.State(notes)
	path := matchPath(m)
	at := -1
	for i, s := range path {
		if s == state {
			at = i
		}
	}
	if at < 0 {
		text, warn := stateText(state, coin)
		l := pg.Theme.Body2(text)
		l.Font.Weight = font.SemiBold
		if warn {
			l.Color = pg.Theme.Color.Danger
		}
		return l.Layout
	}
	var chips []layout.Widget
	for i, s := range path {
		text, _ := stateText(s, coin)
		l := pg.Theme.Caption(text)
		bg := pg.Theme.Color.Gray2
		switch {
		case i == at:
			l.Color, bg = pg.Theme.Color.Surface, pg.Theme.Color.Primary
			l.Font.Weight = font.SemiBold
		case i > at:
			l.Color, bg = pg.Theme.Color.GrayText2, pg.Theme.Color.Surface
		}
		chips = append(chips, func(gtx C) D {
			return cryptomaterial.LinearLayout{
				Width: cryptomaterial.WrapContent, Height: cryptomaterial.WrapContent,
				Background: bg,
				Border:     cryptomaterial.Border{Radius: cryptomaterial.Radius(12)},
				Padding:    layout.Inset{Top: values.MarginPadding4, Bottom: values.MarginPadding4, Left: values.MarginPadding8, Right: values.MarginPadding8},
			}.Layout2(gtx, l.Layout)
		})
	}
	return wrapRow(chips...)
}
