//go:build !android && !ios

package libwallet

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
)

// TestTradingCoinsNoCore: with no DEX client running, the pages are every
// coin a turn-on creates a wallet for, and each read says trading is not
// running; a coin not among them is refused.
func TestTradingCoinsNoCore(t *testing.T) {
	mgr := &AssetsManager{}
	if got := mgr.TradingCoins(); !slices.Equal(got, []string{"BTC", "LTC"}) {
		t.Errorf("no core: coins %v, want [BTC LTC]", got)
	}
	if mgr.TradingRunning() {
		t.Error("no core: running")
	}
	// A read reaching for core panics with none: the panic is its error.
	try := func(f func() error) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		return f()
	}
	if err := try(func() error { _, err := mgr.TradingCoinWallet("BTC"); return err }); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("no core: wallet read %v, want not running", err)
	}
	if err := try(func() error { _, err := mgr.TradingCoinSend("BTC", "addr", 1, false, 1, "pass"); return err }); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("no core: send %v, want not running", err)
	}
	if err := try(func() error { _, _, err := mgr.TradingCoinSendFee("BTC", "addr", 1, false); return err }); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("no core: fee %v, want not running", err)
	}
	if err := try(func() error { _, err := mgr.TradingUnclearSend("BTC"); return err }); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("no core: a send to check %v, want not running", err)
	}
	if err := try(func() error { return mgr.TradingSendChecked("BTC", "tx1") }); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("no core: a send checked %v, want not running", err)
	}
	if err := try(func() error { _, err := mgr.TradingCoinWallet("VAR"); return err }); !errors.Is(err, ErrTradingNotAvailable) {
		t.Errorf("VAR: wallet read %v, want refused", err)
	}
}

// TestTradingCoinsBusy: a DEX client busy starting or stopping holds its
// lock; the pages do not wait on it and read it as not running.
func TestTradingCoinsBusy(t *testing.T) {
	mgr := &AssetsManager{}
	mgr.dex.mu.Lock()
	defer mgr.dex.mu.Unlock()
	done := make(chan bool, 1)
	go func() { done <- mgr.TradingRunning() }()
	select {
	case running := <-done:
		if running {
			t.Fatal("busy client: running")
		}
	case <-time.After(time.Second):
		t.Fatal("TradingRunning waits on a busy DEX client")
	}
}

// TestCoinTxs: core's kinds that bring coins in read as received, the rest as
// sent; an unmined one has no time; the page's reference transaction, which
// core lists first, is left out.
func TestCoinTxs(t *testing.T) {
	in := []*asset.WalletTransaction{
		{ID: "ref", Type: asset.Send},
		{ID: "recv", Type: asset.Receive, Amount: 5, BlockNumber: 10, Timestamp: 1_700_000_000},
		{ID: "redeem", Type: asset.Redeem},
		{ID: "refund", Type: asset.Refund},
		{ID: "bondrefund", Type: asset.RedeemBond},
		{ID: "swap", Type: asset.Swap},
		{ID: "bond", Type: asset.CreateBond},
		{ID: "send", Type: asset.Send, Timestamp: 1_700_000_000}, // unmined
	}
	if tx := coinTxs([]*asset.WalletTransaction{{ID: "mined", BlockNumber: 10}}, ""); !tx[0].Time.IsZero() {
		t.Errorf("mined with no time: time %v", tx[0].Time)
	}
	got := coinTxs(in, "ref")
	var ids []string
	for _, tx := range got {
		ids = append(ids, tx.ID)
		want := tx.ID == "recv" || tx.ID == "redeem" || tx.ID == "refund" || tx.ID == "bondrefund"
		if tx.Received != want {
			t.Errorf("%s: received %v, want %v", tx.ID, tx.Received, want)
		}
	}
	if want := []string{"recv", "redeem", "refund", "bondrefund", "swap", "bond", "send"}; !slices.Equal(ids, want) {
		t.Errorf("ids %v, want %v", ids, want)
	}
	if got[0].Atoms != 5 || got[0].Time != time.Unix(1_700_000_000, 0) {
		t.Errorf("recv: %+v", got[0])
	}
	if !got[len(got)-1].Time.IsZero() {
		t.Errorf("unmined send has time %v", got[len(got)-1].Time)
	}
	if first := coinTxs(in, ""); len(first) != len(in) {
		t.Errorf("first page: %d of %d", len(first), len(in))
	}
}

// TestCoinWalletTotal: the total adds core's balance parts; OrderLocked and
// BondReserves are inside Locked, so not added again.
func TestCoinWalletTotal(t *testing.T) {
	w := CoinWallet{Available: 1, Immature: 2, Locked: 4, OrderLocked: 3, BondReserves: 1, ContractLocked: 8, BondLocked: 16}
	if got := w.Total(); got != 31 {
		t.Errorf("total %d, want 31", got)
	}
}

// TestCoreRefusal: core's refusals of an amount too small to send, from the
// estimate or from Send (dust after the fee, or a fee that takes it all),
// read as ErrTradingAmountTooSmall; any other error passes through.
func TestCoreRefusal(t *testing.T) {
	other := errors.New("insufficient funds")
	dustPath := errors.New("open /Users/dustin/btc: permission denied")
	peerReject := errors.New("sendrawtx error: unmatched backend error: rejected by 1.2.3.4:19335: output is dust, raw tx: 0100")
	peerFunds := errors.New("sendrawtx error: rejected by 1.2.3.4:19335: not enough to cover requested funds, raw tx: 0100")
	feeFloor := errors.New("not enough funds to cover minimum fee rate. 0.00000100 < 0.00000200, raw tx: 0100")
	utxoErr := errors.New("error funding transaction: error getting spendable utxos: connection refused")
	for _, c := range []struct {
		err, want error
	}{
		{errors.New("output value is dust"), ErrTradingAmountTooSmall},
		{errors.New("output value 300 is dust"), ErrTradingAmountTooSmall},
		{errors.New("fees of 500 leave nothing of 400 to send"), ErrTradingAmountTooSmall},
		{asset.ErrInsufficientBalance, ErrTradingInsufficientFunds},
		{other, other},
		{dustPath, dustPath},
		{peerReject, peerReject},
		{errors.New("not enough to cover requested funds. 1000 available in 1 UTXOs"), ErrTradingInsufficientFunds},
		{fmt.Errorf("error funding transaction: %w", asset.ErrInsufficientBalance), ErrTradingInsufficientFunds},
		{peerFunds, peerFunds},
		{feeFloor, feeFloor},
		{utxoErr, utxoErr},
		{nil, nil},
	} {
		if got := coreRefusal(c.err); !errors.Is(got, c.want) || (c.want == nil) != (got == nil) {
			t.Errorf("%v: %v, want %v", c.err, got, c.want)
		}
	}
}

// TestTradingCoinsRunning: with core running, the pages are the coins core
// holds a wallet for: only BTC with no LTC wallet, as with a server listing
// only VAR/BTC.
func TestTradingCoinsRunning(t *testing.T) {
	only := func(sym string) func(uint32) *core.WalletState {
		return func(id uint32) *core.WalletState {
			if coinSymbol(id) == sym {
				return &core.WalletState{}
			}
			return nil
		}
	}
	if got := tradingCoins(only("BTC")); !slices.Equal(got, []string{"BTC"}) {
		t.Errorf("BTC wallet alone: coins %v, want [BTC]", got)
	}
	if got := tradingCoins(only("LTC")); !slices.Equal(got, []string{"LTC"}) {
		t.Errorf("LTC wallet alone: coins %v, want [LTC]", got)
	}
}

// TestCoinWallet: each part of core's balance and sync lands in its own
// field; a wallet core does not hold is not running and its balance is not
// read; a balance core has not read leaves the wallet's parts at zero.
func TestCoinWallet(t *testing.T) {
	st := &core.WalletState{Running: true, Synced: true, Address: "addr", SyncStatus: &asset.SyncStatus{Blocks: 90, TargetHeight: 100}}
	bal := &core.WalletBalance{
		Balance:     &db.Balance{Balance: asset.Balance{Available: 1, Immature: 2, Locked: 4, BondReserves: 8}},
		OrderLocked: 16, ContractLocked: 32, BondLocked: 64,
	}
	w, err := coinWallet("BTC", st, func() (*core.WalletBalance, error) { return bal, nil })
	want := CoinWallet{Symbol: "BTC", Available: 1, Immature: 2, Locked: 4, BondReserves: 8, OrderLocked: 16,
		ContractLocked: 32, BondLocked: 64, Synced: true, Blocks: 90, TargetHeight: 100, Address: "addr"}
	if err != nil || *w != want {
		t.Errorf("wallet %+v, %v; want %+v", w, err, want)
	}
	read := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		_, err = coinWallet("BTC", nil, func() (*core.WalletBalance, error) { read = true; return bal, nil })
	}()
	if !errors.Is(err, ErrTradingNotRunning) || read {
		t.Errorf("no wallet: %v, balance read %v; want not running, unread", err, read)
	}
	other := errors.New("balance error")
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		_, err = coinWallet("BTC", st, func() (*core.WalletBalance, error) { return nil, other })
	}()
	if !errors.Is(err, other) {
		t.Errorf("balance error: %v, want it", err)
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		w, err = coinWallet("BTC", &core.WalletState{Running: true}, func() (*core.WalletBalance, error) { return &core.WalletBalance{OrderLocked: 3}, nil })
	}()
	if err != nil || *w != (CoinWallet{Symbol: "BTC", OrderLocked: 3}) {
		t.Errorf("no balance read, no sync status: %+v, %v", w, err)
	}
}

// TestCoinTxPage: a page after a transaction asks core for one more, starting
// at that transaction, which is left out.
func TestCoinTxPage(t *testing.T) {
	all := []*asset.WalletTransaction{{ID: "c"}, {ID: "b"}, {ID: "a"}} // newest first
	history := func(n int, ref *string) ([]*asset.WalletTransaction, error) {
		start := 0
		if ref != nil {
			start = slices.IndexFunc(all, func(tx *asset.WalletTransaction) bool { return tx.ID == *ref })
		}
		return all[start:min(start+n, len(all))], nil
	}
	for _, c := range []struct {
		n      int
		before string
		want   []string
	}{{1, "", []string{"c"}}, {1, "c", []string{"b"}}, {1, "b", []string{"a"}}, {2, "c", []string{"b", "a"}}, {5, "a", nil}} {
		txs, err := coinTxPage(history, c.n, c.before)
		var ids []string
		for _, tx := range txs {
			ids = append(ids, tx.ID)
		}
		if err != nil || !slices.Equal(ids, c.want) {
			t.Errorf("%d after %q: %v, %v; want %v", c.n, c.before, ids, err, c.want)
		}
	}
}

// TestUnclearSend: core's note of a send that may have gone out, in core's own
// words, is read for its coin until it is checked, the newest first.
func TestUnclearSend(t *testing.T) {
	at := time.Now()
	note := func(coin, tx string, age time.Duration) *db.Notification {
		return coreNote(t, core.TopicSendUnclear, at.Add(-age), coin, tx)
	}
	acked := note("btc", "tx0", 0)
	acked.Ack = true
	notes := []*db.Notification{
		acked, note("ltc", "tx1", time.Minute), note("btc", "tx2", 2*time.Minute), note("btc", "tx3", time.Hour),
		coreNote(t, core.TopicSendError, at, "btc", "tx9"),
	}
	other := *note("btc", "tx8", 0)
	other.DetailText = "in words of another version" // left out, and not the end of the list
	notes = append(notes[:1:1], append([]*db.Notification{&other}, notes[1:]...)...)
	topic := *note("btc", "tx7", 0)
	topic.TopicID = core.TopicSendError // by the topic, not by the words alone
	notes = append(notes, &topic)
	for _, n := range notes {
		n.Id = n.ID()
	}
	for _, c := range []struct {
		id   uint32
		want []string
	}{{btc.BipID, []string{"tx2", "tx3"}}, {ltc.BipID, []string{"tx1"}}} {
		var got []string
		for _, u := range unclearSends(notes, c.id) {
			got = append(got, u.txID)
		}
		if !slices.Equal(got, c.want) {
			t.Fatalf("%s: %v, want %v", coinSymbol(c.id), got, c.want)
		}
	}
	if got := unclearSends(notes, btc.BipID)[1].note; !bytes.Equal(got, notes[4].Id) {
		t.Errorf("tx3's note: %s, want %s", got, notes[4].Id)
	}
}

// sendStub is core for a send.
type sendStub struct {
	notes   []*db.Notification
	noteErr error
	reads   int
	send    func() (asset.Coin, error)
	sends   int
	reading func()   // at each read of the notes
	args    []string // of each send
	noAck   bool     // core fails to store it
}

func (s *sendStub) Notifications(int) ([]*db.Notification, []*db.Notification, error) {
	s.reads++
	if s.reading != nil {
		s.reading()
	}
	return s.notes, nil, s.noteErr
}

func (s *sendStub) AckNotes(ids []dex.Bytes) {
	for _, n := range s.notes {
		n.Ack = n.Ack || !s.noAck && slices.ContainsFunc(ids, func(id dex.Bytes) bool { return bytes.Equal(id, n.Id) })
	}
}

func (s *sendStub) SendAtFeeRate(pass []byte, id uint32, atoms uint64, address string, subtract bool, rate uint64) (asset.Coin, error) {
	s.sends++
	s.args = append(s.args, fmt.Sprintf("%s %d %d %s %v %d", pass, id, atoms, address, subtract, rate))
	return s.send()
}

// TestSendGuard: after a send that may have gone out nothing more of the coin
// is sent until the user has checked it, and never two at a time.
func TestSendGuard(t *testing.T) {
	unclear := &asset.TxMaybeSentError{TxID: "tx1", Err: errors.New("the output is dust")}
	stub := &sendStub{send: func() (asset.Coin, error) { return nil, unclear }}
	var g sendGuard
	do := func(id uint32) error { _, err := g.send(stub, id, 1, "addr", false, 5, "pass"); return err }
	wantUnclear := func(when string, err error, tx string) {
		t.Helper()
		var got *SendUnclearError
		if !errors.As(err, &got) || got.TxID != tx {
			t.Errorf("%s: %v, want %s unclear", when, err, tx)
		}
	}
	wantUnclear("the send", do(btc.BipID), "tx1")
	// Core could not store its note.
	wantUnclear("again", do(btc.BipID), "tx1")
	if stub.sends != 1 {
		t.Fatalf("%d sends, want 1", stub.sends)
	}
	// After a restart, by core's note alone.
	g = sendGuard{}
	n := coreNote(t, core.TopicSendUnclear, time.Now(), "btc", "tx1")
	n.Id = n.ID()
	stub.notes = []*db.Notification{n}
	wantUnclear("after a restart", do(btc.BipID), "tx1")
	if tx, err := g.unclear(stub, btc.BipID); tx != "tx1" || err != nil {
		t.Errorf("read: %q, %v", tx, err)
	}
	stub.send = func() (asset.Coin, error) { return nil, asset.ErrInsufficientBalance }
	if err := do(ltc.BipID); !errors.Is(err, ErrTradingInsufficientFunds) {
		t.Errorf("another coin's send: %v", err)
	}
	if err := g.checked(stub, btc.BipID, "tx1"); err != nil {
		t.Fatal(err)
	}
	if err := do(btc.BipID); !errors.Is(err, ErrTradingInsufficientFunds) {
		t.Errorf("once checked: %v", err)
	}

	if n := stub.reads; do(btc.BipID) == nil || stub.reads != n {
		t.Error("core's notes, a write to its database, are read again for a coin already read")
	}
	g = sendGuard{}
	stub.noteErr = errors.New("disk")
	if err := do(btc.BipID); !errors.Is(err, stub.noteErr) {
		t.Errorf("notes not read: %v", err)
	}
	stub.noteErr = nil
	// Core started again during a send.
	g = sendGuard{}
	stub.send = func() (asset.Coin, error) { g.forget(); return nil, unclear }
	wantUnclear("core started again", do(btc.BipID), "tx1")
}

// sentCoin is a send's result.
type sentCoin struct{ asset.Coin }

func (sentCoin) TxID() string { return "txid" }

// TestSendGuardCoins: a send of one coin, its end, its ID to check and the check
// change nothing of the other coin's.
func TestSendGuardCoins(t *testing.T) {
	for _, ids := range [][2]uint32{{btc.BipID, ltc.BipID}, {ltc.BipID, btc.BipID}} {
		one, other := ids[0], ids[1]
		var g sendGuard
		stub := new(sendStub) // core stores no note
		end := func(err error) func() (asset.Coin, error) {
			return func() (asset.Coin, error) { return sentCoin{}, err }
		}
		send := func(id uint32) error { _, err := g.send(stub, id, 1, "addr", false, 5, "pass"); return err }
		check := func(when string, id uint32, want string) {
			t.Helper()
			if got, err := g.unclear(stub, id); got != want || err != nil {
				t.Errorf("%s: coin %d has %q to check, %v; want %q", when, id, got, err, want)
			}
		}
		stub.send = end(&asset.TxMaybeSentError{TxID: "tx1", Err: errors.New("refused")})
		if err := send(one); err == nil {
			t.Fatal("no unclear send")
		}
		check("its own send", one, "tx1")
		check("the other's send", other, "")
		check("the other read", one, "tx1")
		stub.send = end(nil)
		if err := send(other); err != nil {
			t.Errorf("coin %d, with %d's send to check: %v", other, one, err)
		}
		stub.send = end(&asset.TxMaybeSentError{TxID: "tx2", Err: errors.New("refused")})
		if err := send(other); err == nil {
			t.Fatal("no unclear send")
		}
		if err := g.checked(stub, other, "tx2"); err != nil {
			t.Fatal(err)
		}
		check("checked", other, "")
		check("the other checked", one, "tx1")

		g, stub = sendGuard{}, new(sendStub)
		in, out, first := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		stub.send = func() (asset.Coin, error) { close(in); <-out; return sentCoin{}, nil }
		go func() { first <- send(one) }()
		<-in
		stub.send = end(nil)
		if err := send(other); err != nil {
			t.Errorf("coin %d during %d's send: %v", other, one, err)
		}
		if err := send(one); !errors.Is(err, ErrTradingSendOut) {
			t.Errorf("coin %d a second time, once %d's send has ended: %v", one, other, err)
		}
		close(out)
		if err := <-first; err != nil {
			t.Errorf("the first send: %v", err)
		}
	}
}

// TestSendGuardOrder: what reaches core, and which of several sends is checked.
func TestSendGuardOrder(t *testing.T) {
	var g sendGuard
	in, out := make(chan struct{}, 2), make(chan struct{})
	stub := &sendStub{send: func() (asset.Coin, error) { in <- struct{}{}; <-out; return sentCoin{}, nil }}
	stub.reading = func() {
		if !g.out[btc.BipID] {
			t.Error("the notes are read before the send is marked as under way")
		}
	}
	type result struct {
		txID string
		err  error
	}
	send := func(id uint32) chan result {
		res := make(chan result, 1)
		go func() {
			txID, err := g.send(stub, id, 7, "addr", true, 5, "pass")
			res <- result{txID, err}
		}()
		return res
	}
	first := send(btc.BipID)
	<-in
	stub.reading = nil
	select {
	case got := <-send(btc.BipID):
		if !errors.Is(got.err, ErrTradingSendOut) {
			t.Errorf("a second at once: %+v", got)
		}
	case <-in:
		t.Error("a second at once reaches core")
	}
	other := send(ltc.BipID)
	select {
	case <-in:
	case got := <-other:
		t.Errorf("the other coin's at once: %+v", got)
		other <- got
	case <-time.After(10 * time.Second):
		t.Error("the other coin's send does not start")
	}
	close(out)
	if got := <-first; got.txID != "txid" || got.err != nil {
		t.Errorf("the send: %+v", got)
	}
	<-other
	if want := []string{fmt.Sprintf("pass %d 7 addr true 5", btc.BipID), fmt.Sprintf("pass %d 7 addr true 5", ltc.BipID)}; !slices.Equal(stub.args, want) {
		t.Errorf("sent %q, want %q", stub.args, want)
	}

	// Two to check: the newer first, each by its own ID.
	at := time.Now()
	stub = &sendStub{notes: []*db.Notification{
		coreNote(t, core.TopicSendUnclear, at, "btc", "tx2"), coreNote(t, core.TopicSendUnclear, at.Add(-time.Hour), "btc", "tx1"),
	}}
	for _, n := range stub.notes {
		n.Id = n.ID()
	}
	check := func(when, want string) {
		t.Helper()
		if got, err := g.unclear(stub, btc.BipID); got != want || err != nil {
			t.Errorf("%s: %q to check, %v; want %q", when, got, err, want)
		}
	}
	g = sendGuard{}
	check("two notes", "tx2")
	stub.noAck = true
	if err := g.checked(stub, btc.BipID, "tx2"); err != nil {
		t.Fatal(err)
	}
	check("not stored as checked", "tx2")
	stub.noAck, stub.noteErr = false, errors.New("disk")
	if err := g.checked(stub, btc.BipID, "tx2"); !errors.Is(err, stub.noteErr) {
		t.Errorf("notes not read: %v", err)
	}
	stub.noteErr = nil
	if err := g.checked(stub, btc.BipID, "tx2"); err != nil {
		t.Fatal(err)
	}
	check("the newer checked", "tx1")
	g.set(btc.BipID, "tx3") // core could not store its note
	if err := g.checked(stub, btc.BipID, "tx1"); err != nil {
		t.Fatal(err)
	}
	check("another checked", "tx3")
}
