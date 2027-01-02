//go:build harness && !android && !ios

// Requires monetarium-dex's VAR, BTC, LTC and dcrdex simnet harnesses.

package libwallet

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/order"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// chainTx is a transaction as either node's JSON has it.
type chainTx struct {
	Txid string
	Vout []struct{ ScriptPubKey struct{ Type string } }
}

func nodeJSON(t *testing.T, id uint32, out any, args ...string) {
	t.Helper()
	var raw string
	if id == mon.BipID {
		raw = varCtl(t, "alpha_node", args...)
	} else {
		raw = nativeCtl(t, dex.BipIDSymbol(id), "alpha", args...)
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		t.Fatalf("%v: %v: %.200s", args, err, raw)
	}
}

func height(t *testing.T, id uint32) (n int) {
	t.Helper()
	nodeJSON(t, id, &n, "getblockcount")
	return n
}

// contracts are the transactions with a swap contract that the coin's node has in
// its mempool and in its blocks after height from. No bond is posted meanwhile.
func contracts(t *testing.T, id uint32, from int) (txids []string) {
	t.Helper()
	add := func(tx chainTx) {
		for _, out := range tx.Vout {
			if typ := out.ScriptPubKey.Type; typ == "scripthash" || typ == "witness_v0_scripthash" {
				txids = append(txids, tx.Txid)
				return
			}
		}
	}
	var pool []string
	nodeJSON(t, id, &pool, "getrawmempool")
	for _, txid := range pool {
		var tx chainTx
		nodeJSON(t, id, &tx, "getrawtransaction", txid, "1")
		add(tx)
	}
	hash := func(h int) string {
		if id == mon.BipID {
			return varCtl(t, "alpha_node", "getblockhash", strconv.Itoa(h))
		}
		return nativeCtl(t, dex.BipIDSymbol(id), "alpha", "getblockhash", strconv.Itoa(h))
	}
	for h := from + 1; h <= height(t, id); h++ {
		var txs []chainTx
		if id == mon.BipID {
			var block struct{ RawTx []chainTx }
			nodeJSON(t, id, &block, "getblock", hash(h), "true", "true")
			txs = block.RawTx
		} else {
			var block struct{ Tx []chainTx }
			nodeJSON(t, id, &block, "getblock", hash(h), "2")
			txs = block.Tx
		}
		for _, tx := range txs {
			add(tx)
		}
	}
	return txids
}

// suspendBTC stops the BTC harness's alpha node, the only peer of core's BTC
// wallet on simnet, without closing its connections, until goOn or the test's end.
func suspendBTC(t *testing.T) (goOn func()) {
	t.Helper()
	out, err := exec.Command("lsof", "-ti", "tcp:20575", "-sTCP:LISTEN").Output()
	pid, perr := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || perr != nil {
		t.Fatalf("alpha's process: %q, %v", out, err)
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	goOn = sync.OnceFunc(func() { syscall.Kill(pid, syscall.SIGCONT) })
	t.Cleanup(goOn)
	return goOn
}

// btcOffline takes the BTC harness's alpha node off the network until online or the
// test's end, and then waits for the harness's other node, which is the
// counterparty's.
func btcOffline(t *testing.T) (online func()) {
	t.Helper()
	btcCtl(t, "alpha", "setnetworkactive", "false")
	online = sync.OnceFunc(func() {
		btcCtl(t, "alpha", "setnetworkactive", "true")
		waitFor(t, "the BTC nodes connected again", 3*time.Minute, func() bool { return btcCtl(t, "beta", "getconnectioncount") != "0" })
	})
	t.Cleanup(online)
	return online
}

// TestKilledSkarb is Skarb as a process of its own, for killed: it books an
// order and kills itself once its swap is on record and not known as sent.
func TestKilledSkarb(t *testing.T) {
	dir := os.Getenv("KILLED_SKARB")
	if dir == "" {
		t.Skip("run by killed")
	}
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.OpenWallets(hStartup); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartTrading(hStartup, nil); err != nil {
		t.Fatal(err)
	}
	id, _ := strconv.Atoi(os.Getenv("KILLED_WALLET"))
	w := mgr.WalletWithID(id).(*dcr.Asset)
	w.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "127.0.0.1:19660;127.0.0.1:19670")
	if err := w.SpvSync(); err != nil {
		t.Fatal(err)
	}
	c := mgr.dex.core
	for _, id := range []uint32{mon.BipID, btc.BipID} {
		waitFor(t, "the wallets synced, with peers", 2*time.Minute, func() bool {
			st := c.WalletState(id)
			return st != nil && st.Synced && st.PeerCount > 0
		})
	}
	r := &swapRig{t: t, h: &tradingHarness{mgr: mgr, w: w, core: c}, quote: btc.BipID}
	oid := r.order(c, hStartup, os.Getenv("KILLED_SELLS") == "true")
	waitFor(t, "the order booked", time.Minute, func() bool {
		ord, err := c.Order(oid)
		return err == nil && ord.Status == order.OrderStatusBooked
	})
	fmt.Printf("\nBOOKED %s\n", oid)
	for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); time.Sleep(time.Millisecond) {
		// From the database: the order's own read waits for the send.
		ords, err := c.Orders(&core.OrderFilter{Hosts: []string{vardexHosts[utils.Simulation]}})
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range ords {
			if slices.ContainsFunc(o.Matches, func(m *core.Match) bool { return m.SwapUnsent }) {
				syscall.Kill(os.Getpid(), syscall.SIGKILL)
			}
		}
	}
}

// killed runs Skarb, the maker, in its own process until the counterparty has
// matched its order and the kill -9, with the swap on record and not known as sent. A
// BTC node, suspended, does not have it. It returns the order.
func (r *swapRig) killed(sells bool) dex.Bytes {
	r.t.Helper()
	t, pays := r.t, map[bool]uint32{true: mon.BipID, false: r.quote}[sells]
	shutdown(r.h.mgr)
	cmd := exec.Command(os.Args[0], "-test.run", "^TestKilledSkarb$", "-test.v", "-test.timeout", "8m")
	cmd.Env = append(os.Environ(), "KILLED_SKARB="+filepath.Dir(r.h.mgr.params.RootDir),
		fmt.Sprintf("KILLED_WALLET=%d", r.h.w.GetWalletID()), fmt.Sprintf("KILLED_SELLS=%t", sells))
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	booked, ended := make(chan string, 1), make(chan struct{})
	go func() {
		defer close(ended)
		lines := bufio.NewScanner(pipe)
		lines.Buffer(nil, 1<<20)
		for lines.Scan() {
			fmt.Println("  killed:", lines.Text())
			if id, is := strings.CutPrefix(lines.Text(), "BOOKED "); is {
				booked <- id
			}
		}
	}()
	var id dex.Bytes
	select {
	case s := <-booked:
		if err := id.UnmarshalJSON([]byte(`"` + s + `"`)); err != nil {
			t.Fatal(err)
		}
	case <-ended:
		t.Fatal("Skarb's process ended with no order booked")
	case <-time.After(5 * time.Minute):
		t.Fatal("no order booked")
	}
	from := height(t, pays)
	goOn := func() {}
	if !sells {
		goOn = suspendBTC(t)
	}
	r.order(r.cp, "counterparty pass", !sells)
	select {
	case <-ended:
	case <-time.After(2 * time.Minute):
		t.Fatal("Skarb's process runs on: its swap was not seen on record")
	}
	cmd.Wait()
	goOn()
	n := len(contracts(t, pays, from))
	if t.Logf("%d contracts on the node after the kill", n); !sells && n > 0 {
		t.Fatal("the suspended node has the swap")
	}
	return id
}

// shows checks what the user sees of Skarb's one open match, whose swap is on
// record and not known as sent: its state, its order's one line and the quit
// warning's row.
func (h *tradingHarness) shows(t *testing.T, when string, state MatchState, line OrderTopic, row func(ActiveMatch) bool) {
	t.Helper()
	orders, err := h.mgr.TradingOpenOrders()
	if err != nil || len(orders) != 1 || len(orders[0].Matches) != 1 {
		t.Fatalf("%s: open orders %+v, %v", when, orders, err)
	}
	m, now := &orders[0].Matches[0], time.Now()
	notes, err := h.mgr.TradingOrderNotes(orders[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	lines := orders[0].Lines(notes, now)
	_, refundFrom := m.Times(now)
	rows, _ := h.mgr.OpenTrades()
	t.Logf("%s: state %d, lines %v, refund from %v, swap %q; the quit warning's rows %+v", when, m.State(notes), lines, refundFrom, m.Swap, rows)
	if !m.SwapUnsent || m.Swap == "" || m.State(notes) != state || !slices.Equal(lines, []OrderTopic{line}) {
		t.Errorf("%s: %+v, want state %d and the line %s", when, m, state, line)
	}
	if len(rows) != 1 || !row(rows[0]) {
		t.Errorf("%s: the quit warning's rows %+v", when, rows)
	}
}

func TestSwapUnsentBTC(t *testing.T) { testSwapKilled(t, false, false) }
func TestSwapUnsentVAR(t *testing.T) { testSwapKilled(t, true, false) }

// The new wallet has neither the swap nor its coins: core's record sends it.
func TestSwapUnsentRepair(t *testing.T) { testSwapKilled(t, false, true) }

// testSwapKilled: kill -9 right after Skarb's swap is on record, before core knows
// that it is out. Skarb starts with no peer for the coin it pays in and shows the
// swap as not sent; the wallet may be repaired then. With the peer back one swap is
// on the chain, that on record, and the match ends in a redeem or a refund.
func testSwapKilled(t *testing.T, sells, repair bool) {
	r := newRepairRig(t, btc.BipID)
	pays, coin := uint32(btc.BipID), "BTC"
	if sells {
		pays, coin = mon.BipID, "VAR"
		pauseVARMiner(t)
	}
	from := height(t, pays)
	id := r.killed(sells)

	shown := func(h *tradingHarness) {
		t.Helper()
		h.shows(t, coin, MatchMatched, NoteSwapSendError, func(row ActiveMatch) bool { return row.OwnStepDue && !row.MaySleep })
	}
	const peers = "127.0.0.1:19660;127.0.0.1:19670"
	if sells {
		r.h = r.h.startAgain(t, peers, shown)
	} else {
		online := btcOffline(t)
		if repair {
			overwrite(t, filepath.Join(r.folder(), "wallet.db"), 0, 64<<10)
		}
		r.h = r.h.startAgain(t, peers, nil)
		if !repair {
			shown(r.h)
		} else {
			r.state("damaged", RepairNotOpened)
			r.repair("with a swap not sent")
			shown(r.h)
			if _, err := r.h.mgr.TradingCoinSend("BTC", btcCtl(t, "alpha", "getnewaddress"), 1e5, false, 5, hStartup); !errors.Is(err, ErrTradingSwapUnsent) {
				t.Errorf("a send during the repaired wallet's scan: %v", err)
			}
		}
		online()
	}
	if r.match(id).Swap == nil { // the client recorded it only once sent: its coins may be lost
		t.Fatalf("Skarb started again with no swap on record, and the chain has the contracts %v", contracts(t, pays, from))
	}
	onRecord := r.match(id).Swap.StringID
	r.mined("the swap known as sent", 3*time.Minute, func() bool { return !r.match(id).SwapUnsent })
	if repair {
		r.synced("repaired")
		for range syncedLooks {
			r.h.mgr.dex.repair.look(btc.BipID, r.h.core.WalletState(btc.BipID), true)
		}
		r.state("the swap sent by itself", RepairNone)
	}
	r.mined("the match's end", 8*time.Minute, func() bool { m := r.match(id); return m.Redeem != nil || m.Refund != nil })
	m := r.match(id)
	t.Logf("redeemed %v, refunded %v", m.Redeem != nil, m.Refund != nil)
	if got := contracts(t, pays, from); len(got) != 1 || !strings.HasPrefix(onRecord, got[0]) {
		t.Errorf("contracts on the chain %v, want one, that on record: %s", got, onRecord)
	}
}

// TestSwapNeverSent: kill -9 with Skarb's swap on record and not sent, a wallet made
// again, and no peer until the swap's lock time is over. Skarb shows the match as
// failed; with the peer back the coins are free, nothing is on the chain, and the
// computer may sleep.
func TestSwapNeverSent(t *testing.T) {
	r := newRepairRig(t, btc.BipID)
	from := height(t, btc.BipID)
	id := r.killed(false)
	online := btcOffline(t)
	overwrite(t, filepath.Join(r.folder(), "wallet.db"), 0, 64<<10)
	r.h = r.h.startAgain(t, "127.0.0.1:19660;127.0.0.1:19670", nil)
	r.repair("with a swap not sent")
	waitFor(t, "the match revoked", 5*time.Minute, func() bool { return r.match(id).Revoked })
	if from := refundFrom(dex.Simnet, order.Maker, r.match(id).Stamp); time.Now().Before(from) {
		r.h.shows(t, "revoked, before the lock time", MatchRevoked, MatchSwapUnsent, func(row ActiveMatch) bool { return !row.MaySleep && !row.OwnStepDue })
		time.Sleep(time.Until(from))
	}
	r.h.shows(t, "past the lock time, no peer", MatchRevoked, MatchSwapUnsent, func(row ActiveMatch) bool { return !row.MaySleep && row.RefundFrom.IsZero() })
	online()
	r.synced("the peer back")
	r.mined("the coins free", 5*time.Minute, func() bool {
		w, err := r.h.mgr.TradingCoinWallet("BTC")
		return err == nil && w.OrderLocked == 0 && w.ContractLocked == 0 && w.Available > 0 && w.Available == w.Total()
	})
	r.h.shows(t, "the coins free", MatchRevoked, MatchSwapUnsent, func(row ActiveMatch) bool { return row.MaySleep })
	if got := contracts(t, btc.BipID, from); len(got) != 0 {
		t.Errorf("contracts on the chain: %v", got)
	}
}

// TestMissedRedemption: Skarb, the taker, sells VAR and quits with its swap unmined;
// the maker redeems it. Started again past both lock times, with its VAR wallet
// syncing only after core's login, Skarb finds the redemption with no other restart.
func TestMissedRedemption(t *testing.T) {
	r := newRepairRig(t, btc.BipID)
	pauseVARMiner(t) // no VAR block until Skarb is closed: its swap is unmined then
	cpID := r.order(r.cp, "counterparty pass", false)
	waitFor(t, "the counterparty's order booked", time.Minute, func() bool {
		ord, err := r.cp.Order(cpID)
		return err == nil && ord.Status == order.OrderStatusBooked
	})
	id := r.order(r.h.core, hStartup, true)
	waitFor(t, "Skarb's swap known to the maker", 2*time.Minute, func() bool {
		if r.cpMatch(cpID).CounterSwap != nil {
			return true
		}
		if m := r.match(id); m == nil || m.Swap == nil {
			btcCtl(t, "mine-alpha", "1")
		}
		time.Sleep(time.Second)
		return false
	})
	if m := r.match(id); m.Swap == nil || m.Redeem != nil || m.Swap.Confs != nil && m.Swap.Confs.Count > 0 {
		t.Fatalf("Skarb's match at the quit: %+v", m)
	}
	shutdown(r.h.mgr)
	mineVAR(t, 1)
	waitFor(t, "the maker's redeem", time.Minute, func() bool { return r.cpMatch(cpID).Redeem != nil })
	redeemed := time.Now()
	mineVAR(t, 1)
	btcCtl(t, "mine-alpha", "1")
	r.stopCp()
	time.Sleep(time.Until(redeemed.Add(4 * time.Minute))) // the lock times, 1 and 2 min, and the server's revoke
	r.h = r.h.restart(t)
	start := time.Now()
	waitFor(t, "Skarb's redeem, with no other restart", 2*time.Minute, func() bool { return r.match(id).Redeem != nil })
	t.Logf("redeemed %v after the sync", time.Since(start).Round(time.Second))
}

// peerProxy stands between a VAR wallet and its only peer: it can go silent, when
// the wallet asks for a block, then away, then come back.
type peerProxy struct {
	addr, to string
	mu       sync.Mutex
	armed    bool // silent from the next block on
	held     bool // silent
	off      bool // away
	conns    []net.Conn
}

func newPeerProxy(t *testing.T, to string) *peerProxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &peerProxy{addr: l.Addr().String(), to: to}
	t.Cleanup(func() { l.Close(); p.away(true) })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", p.to)
			p.mu.Lock()
			if err != nil || p.off {
				in.Close()
				if err == nil {
					out.Close()
				}
				p.mu.Unlock()
				continue
			}
			p.conns = append(p.conns, in, out)
			p.mu.Unlock()
			go p.pipe(in, out)
			go p.pipe(out, in)
		}
	}()
	return p
}

// pipe copies the messages, one at a time.
func (p *peerProxy) pipe(dst, src net.Conn) {
	defer dst.Close()
	defer src.Close()
	for {
		msg := make([]byte, 24) // magic, command, length, checksum
		if _, err := io.ReadFull(src, msg); err != nil {
			return
		}
		block := strings.TrimRight(string(msg[4:16]), "\x00") == "block"
		msg = append(msg, make([]byte, binary.LittleEndian.Uint32(msg[16:]))...)
		if _, err := io.ReadFull(src, msg[24:]); err != nil {
			return
		}
		p.mu.Lock()
		if p.armed && block {
			p.armed, p.held = false, true
		}
		p.mu.Unlock()
		for p.silent() {
			time.Sleep(50 * time.Millisecond)
		}
		if _, err := dst.Write(msg); err != nil {
			return
		}
	}
}

func (p *peerProxy) silent() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held
}

func (p *peerProxy) silentAtBlock() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed = true
}

func (p *peerProxy) away(off bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed, p.held, p.off = false, false, off
	if off {
		for _, c := range p.conns {
			c.Close()
		}
		p.conns = nil
	}
}

// TestRefundPeerLost: Skarb, the maker, sold VAR to a counterparty that quit, and is
// started again past its lock time. Its VAR wallet's only peer goes silent as the
// refund's search asks it for the swap's block, then away, then comes back. The
// wallet's sync ends with its last peer and starts again by itself; the refund
// goes out then, with no click and no restart. A quit in such an outage does not
// wait for the search.
func TestRefundPeerLost(t *testing.T) {
	r := newRepairRig(t, btc.BipID)
	pauseVARMiner(t)
	id := r.trade(true, nil)
	waitFor(t, "the match", time.Minute, func() bool { return r.match(id) != nil })
	r.stopCp()
	r.maker("refund", id)
	r.mined("Skarb's swap", 2*time.Minute, func() bool { return r.match(id).Swap != nil })
	mineVAR(t, 1)
	r.h.settle(t)
	lock := refundFrom(dex.Simnet, order.Maker, r.match(id).Stamp)
	shutdown(r.h.mgr)
	time.Sleep(time.Until(lock.Add(5 * time.Second)))
	mineVAR(t, 12) // the chain's median time, of 11 blocks, is past the lock time now
	searches := func() bool {
		buf := make([]byte, 16<<20)
		return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "mon.(*ExchangeWallet).refundTx")
	}
	// outage starts Skarb and takes the peer away under the search, which waits 40 s.
	// It does not ask core for the match: that call waits for the search.
	outage := func() (*peerProxy, time.Time) {
		proxy := newPeerProxy(t, "127.0.0.1:19660")
		proxy.silentAtBlock()
		r.h = r.h.startAgain(t, proxy.addr, nil)
		waitFor(t, "the refund's search, with the peer silent", time.Minute, func() bool { return proxy.silent() && searches() })
		if time.Sleep(3 * time.Second); !searches() {
			t.Fatal("the refund's search does not wait for the peer")
		}
		start := time.Now()
		proxy.away(true)
		waitFor(t, "state not reached: the sync's end", time.Minute, func() bool { return !r.h.w.IsSynced() && r.h.w.ConnectedPeers() == 0 })
		return proxy, start
	}
	outage()
	if !searches() {
		t.Fatal("state not reached: the search ended with the sync")
	}
	quit := time.Now()
	shutdown(r.h.mgr)
	if took := time.Since(quit); took > 10*time.Second {
		t.Errorf("a quit in the outage took %v", took.Round(time.Second))
	}
	proxy, start := outage()
	time.Sleep(15 * time.Second)
	if r.match(id).Refund != nil {
		t.Fatal("state not reached: refunded with the peer away")
	}
	proxy.away(false)
	waitFor(t, "the VAR wallet synced again, by itself", 2*time.Minute, r.h.w.IsSynced)
	r.mined("the refund", 8*time.Minute, func() bool { return r.match(id).Refund != nil })
	t.Logf("refunded %v after the peer went away", time.Since(start).Round(time.Second))
}

// TestRedeemPeerLost: Skarb, the maker, buys VAR. Its VAR wallet, unlocked, loses
// its only peer with the counterparty's swap known and not mined yet; the swap is
// mined in the outage. With the peer back the redeem goes out, with no click. A
// sync turned off in the pause after its end stays off.
func TestRedeemPeerLost(t *testing.T) {
	r := newSwapRig(t)
	pauseVARMiner(t)
	proxy := newPeerProxy(t, "127.0.0.1:19660")
	shutdown(r.h.mgr)
	r.h = r.h.startAgain(t, proxy.addr, nil)
	w := r.h.w
	id := r.trade(false, nil)
	waitFor(t, "the counterparty's swap known to Skarb", 3*time.Minute, func() bool {
		if m := r.match(id); m != nil && m.CounterSwap != nil {
			return true
		}
		btcCtl(t, "mine-alpha", "1")
		time.Sleep(time.Second)
		return false
	})
	r.maker("redeem", id)
	if err := w.UnlockWallet(hSpend); err != nil {
		t.Fatal(err)
	}
	ended := func() bool { return !w.IsSynced() && w.ConnectedPeers() == 0 }
	start := time.Now()
	proxy.away(true)
	waitFor(t, "state not reached: the sync's end", time.Minute, ended)
	waitFor(t, "the wallet locked by the sync's end", 10*time.Second, w.IsLocked)
	mineVAR(t, 1) // the redeem is due
	time.Sleep(15 * time.Second)
	if m := r.match(id); m.Status != order.TakerSwapCast || m.Redeem != nil || w.IsSynced() {
		t.Fatalf("state not reached: match %v, redeem %v, synced %v with the peer away", m.Status, m.Redeem, w.IsSynced())
	}
	proxy.away(false)
	r.mined("the redeem", 4*time.Minute, func() bool { return r.match(id).Redeem != nil })
	t.Logf("redeemed %v after the peer went away", time.Since(start).Round(time.Second))

	waitFor(t, "the VAR wallet synced", time.Minute, w.IsSynced)
	proxy.away(true)
	waitFor(t, "state not reached: the pause", time.Minute, func() bool { return ended() && w.IsSyncing() })
	w.CancelSync()
	proxy.away(false)
	for off := time.Now(); time.Since(off) < 70*time.Second; time.Sleep(200 * time.Millisecond) {
		if w.IsSyncing() || w.IsSynced() {
			t.Fatalf("the sync turned off started again after %v", time.Since(off).Round(time.Second))
		}
	}
}

func TestSendPeerSilent(t *testing.T)   { testSendUnanswered(t, false) }
func TestSendWalletClosed(t *testing.T) { testSendUnanswered(t, true) }

// testSendUnanswered: a user's BTC send whose only peer does not answer, and with
// closes Skarb quits in the middle of it. The user is told that it is sent or that
// it may be, never that it failed, and the recipient is paid once, with no second
// send by the user.
func testSendUnanswered(t *testing.T, closes bool) {
	h := newTradingHarness(t)
	addr, err := h.core.NewDepositAddress(btc.BipID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // a second send could take the other coin
		btcCtl(t, "alpha", "sendtoaddress", addr, "0.1")
	}
	btcCtl(t, "mine-alpha", "1")
	waitFor(t, "the deposits", nativeCredit, func() bool {
		w, err := h.mgr.TradingCoinWallet("BTC")
		return err == nil && w.Available == 2e7 && w.Synced
	})
	const atoms uint64 = 1e6
	dest := btcCtl(t, "alpha", "getnewaddress")
	_, rate, err := h.mgr.TradingCoinSendFee("BTC", dest, atoms, false)
	if err != nil {
		t.Fatal(err)
	}
	goOn := suspendBTC(t)
	type result struct {
		txid string
		err  error
		took time.Duration
	}
	sent, start := make(chan result, 1), time.Now()
	go func() {
		txid, err := h.mgr.TradingCoinSend("BTC", dest, atoms, false, rate, hStartup)
		sent <- result{txid, err, time.Since(start)}
	}()
	if closes {
		time.Sleep(500 * time.Millisecond)
		if len(sent) > 0 {
			t.Fatal("the send ended before the quit")
		}
		quit := time.Now()
		shutdown(h.mgr)
		t.Logf("the quit took %v", time.Since(quit).Round(100*time.Millisecond))
	}
	if !closes {
		time.Sleep(500 * time.Millisecond)
		if _, err := h.mgr.TradingCoinSend("BTC", dest, atoms, false, rate, hStartup); !errors.Is(err, ErrTradingSendOut) {
			t.Errorf("a second send while the first is under way: %v", err)
		}
	}
	res := <-sent
	t.Logf("the send, after %v: %q, %v", res.took.Round(100*time.Millisecond), res.txid, res.err)
	goOn()
	if closes {
		h = h.restart(t)
	}
	var maybe *SendUnclearError
	if res.err != nil && !errors.As(res.err, &maybe) {
		t.Errorf("told as failed: %v", res.err)
	}
	want := ""
	if maybe != nil {
		want = maybe.TxID
		if _, err := h.mgr.TradingCoinSend("BTC", dest, atoms, false, rate, hStartup); !errors.As(err, &maybe) {
			t.Errorf("a second send: %v, want it refused", err)
		}
	}
	if tx, err := h.mgr.TradingUnclearSend("BTC"); tx != want || err != nil {
		t.Errorf("to check: %q, %v; want %q", tx, err, want)
	}
	paid := func(confs string) uint64 {
		got, err := strconv.ParseFloat(btcCtl(t, "alpha", "getreceivedbyaddress", dest, confs), 64)
		if err != nil {
			t.Fatal(err)
		}
		return uint64(math.Round(got * 1e8))
	}
	waitFor(t, "the payment, with no second send", 3*time.Minute, func() bool {
		btcCtl(t, "mine-alpha", "1")
		time.Sleep(2 * time.Second)
		return paid("1") > 0
	})
	time.Sleep(5 * time.Second)
	if got := paid("0"); got != atoms {
		t.Errorf("the recipient got %d, want %d once", got, atoms)
	}
	waitFor(t, "the send in Transactions", time.Minute, func() bool {
		txs, err := h.mgr.TradingCoinTxs("BTC", 20, "")
		return err == nil && slices.ContainsFunc(txs, func(tx CoinTx) bool { return !tx.Received && tx.Atoms == atoms && !tx.Time.IsZero() })
	})
}

// refusingPeer is a BTC peer before another node: it asks the wallet for each
// transaction, passes it on and then rejects it.
type refusingPeer struct {
	addr string
	mu   sync.Mutex
	txs  []string // the IDs of those it took
	conn net.Conn // the wallet's; nil with none
}

func newRefusingPeer(t *testing.T, to string) *refusingPeer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &refusingPeer{addr: l.Addr().String()}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				in.Close()
				continue
			}
			p.mu.Lock()
			p.conn = in
			p.mu.Unlock()
			t.Cleanup(func() { in.Close(); out.Close() })
			go p.pass(in, out, func([]byte, string, []byte) bool { return true })
			go p.pass(out, in, func(magic []byte, cmd string, payload []byte) bool { return p.fromWallet(in, magic, cmd, payload) })
		}
	}()
	return p
}

// pass copies the messages that on lets through, one at a time.
func (p *refusingPeer) pass(dst, src net.Conn, on func(magic []byte, cmd string, payload []byte) bool) {
	defer dst.Close()
	defer src.Close()
	for {
		head := make([]byte, 24) // magic, command, length, checksum
		if _, err := io.ReadFull(src, head); err != nil {
			return
		}
		payload := make([]byte, binary.LittleEndian.Uint32(head[16:]))
		if _, err := io.ReadFull(src, payload); err != nil {
			return
		}
		if !on(head[:4], strings.TrimRight(string(head[4:16]), "\x00"), payload) {
			continue
		}
		p.mu.Lock()
		_, err := dst.Write(append(head, payload...))
		p.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (p *refusingPeer) fromWallet(wallet net.Conn, magic []byte, cmd string, payload []byte) (pass bool) {
	send := func(cmd string, payload []byte) {
		head := make([]byte, 24)
		copy(head, magic)
		copy(head[4:16], cmd)
		binary.LittleEndian.PutUint32(head[16:], uint32(len(payload)))
		sum := sha256.Sum256(payload)
		sum = sha256.Sum256(sum[:])
		copy(head[20:], sum[:4])
		wallet.Write(append(head, payload...))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case cmd == "inv" && len(payload) == 37 && payload[1] == 1: // of one transaction
		id := slices.Clone(payload[5:])
		slices.Reverse(id)
		p.txs = append(p.txs, hex.EncodeToString(id))
		send("getdata", payload)
		return false
	case cmd == "tx" && len(p.txs) > 0:
		id, _ := hex.DecodeString(p.txs[len(p.txs)-1])
		slices.Reverse(id)
		const reason = "refused"
		reject := append([]byte{2, 't', 'x', 0x40, byte(len(reason))}, reason...) // 0x40: not standard
		send("reject", append(reject, id...))
	}
	return true
}

func (p *refusingPeer) took() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.txs)
}

// TestSendRefused: the BTC wallet's only peer takes a user's send, passes it on and
// rejects it. Skarb tells that it may be on the way, and sends no more BTC, also
// after a restart, until the user has checked. The recipient is paid by the first.
func TestSendRefused(t *testing.T) {
	h := newTradingHarness(t)
	addr, err := h.core.NewDepositAddress(btc.BipID)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // a second send could take the other coin
		btcCtl(t, "alpha", "sendtoaddress", addr, "0.1")
	}
	btcCtl(t, "mine-alpha", "1")
	waitFor(t, "the deposits", nativeCredit, func() bool {
		w, err := h.mgr.TradingCoinWallet("BTC")
		return err == nil && w.Available == 2e7 && w.Synced
	})
	const atoms uint64 = 1e6
	dest := btcCtl(t, "alpha", "getnewaddress")
	_, rate, err := h.mgr.TradingCoinSendFee("BTC", dest, atoms, false)
	if err != nil {
		t.Fatal(err)
	}
	send := func() (string, error) { return h.mgr.TradingCoinSend("BTC", dest, atoms, false, rate, hStartup) }
	peers := func(n uint32) {
		t.Helper()
		waitFor(t, fmt.Sprintf("%d BTC peers", n), 2*time.Minute, func() bool { return h.core.WalletState(btc.BipID).PeerCount == n })
	}
	peer := newRefusingPeer(t, "[::1]:20576") // the harness's beta node; alpha also listens on 127.0.0.1:20576
	if err := h.core.AddWalletPeer(btc.BipID, peer.addr); err != nil {
		t.Fatal(err)
	}
	peers(2)
	online := btcOffline(t)
	peers(1)

	start := time.Now()
	txid, err := send()
	t.Logf("the send, after %v: %q, %v; the peer took %v", time.Since(start).Round(100*time.Millisecond), txid, err, peer.took())
	var maybe *SendUnclearError
	if !errors.As(err, &maybe) || !slices.Contains(peer.took(), maybe.TxID) {
		_, again := send()
		t.Fatalf("the send: %v, want it unclear; one more: %v; the peer took %v", err, again, peer.took())
	}
	first := maybe.TxID
	refused := func(when string) {
		t.Helper()
		if tx, err := h.mgr.TradingUnclearSend("BTC"); tx != first || err != nil {
			t.Errorf("%s: to check %q, %v; want %s", when, tx, err, first)
		}
		if _, err := send(); !errors.As(err, &maybe) || maybe.TxID != first {
			t.Errorf("%s: a second send %v, want it refused", when, err)
		}
	}
	refused("at once")
	if err := h.core.RemoveWalletPeer(btc.BipID, peer.addr); err != nil {
		t.Fatal(err)
	}
	raw := btcCtl(t, "beta", "getrawtransaction", first) // it is out
	online()
	btcCtl(t, "alpha", "sendrawtransaction", raw)
	h = h.restart(t)
	refused("after a restart")
	paid := func(want uint64) {
		t.Helper()
		waitFor(t, fmt.Sprintf("%d paid", want), 3*time.Minute, func() bool {
			btcCtl(t, "mine-alpha", "1")
			time.Sleep(2 * time.Second)
			got, err := strconv.ParseFloat(btcCtl(t, "alpha", "getreceivedbyaddress", dest, "1"), 64)
			return err == nil && uint64(math.Round(got*1e8)) == want
		})
	}
	paid(atoms)
	waitFor(t, "the send in Transactions", 2*time.Minute, func() bool {
		txs, err := h.mgr.TradingCoinTxs("BTC", 20, "")
		return err == nil && slices.ContainsFunc(txs, func(tx CoinTx) bool { return tx.ID == first && !tx.Received })
	})
	refused("with the first paid")
	if err := h.mgr.TradingSendChecked("BTC", first); err != nil {
		t.Fatal(err)
	}
	if txid, err := send(); err != nil || txid == "" || txid == first {
		t.Errorf("once checked: %q, %v", txid, err)
	}
	paid(2 * atoms)
}

// TestNewLTCWalletFees: a new LTC wallet takes a rate over its own limit of 100
// litoshi/vB for none, and sends at its own fallback of 10, not at BTC's 100.
func TestNewLTCWalletFees(t *testing.T) {
	h := newTradingHarness(t)
	h.ltcSynced(t)
	addr, err := h.core.NewDepositAddress(ltc.BipID)
	if err != nil {
		t.Fatal(err)
	}
	const deposit uint64 = 1e8
	nativeCtl(t, "ltc", "alpha", "sendtoaddress", addr, "1")
	nativeCtl(t, "ltc", "mine-alpha", "1")
	waitFor(t, "the deposit", nativeCredit, func() bool {
		w, err := h.mgr.TradingCoinWallet("LTC")
		return err == nil && w.Available == deposit && w.Synced
	})
	left := deposit
	for _, c := range []struct{ rate, want uint64 }{{150, 10}, {50, 50}} {
		dest := nativeCtl(t, "ltc", "alpha", "getnewaddress")
		const atoms uint64 = 1e6
		txid, err := h.mgr.TradingCoinSend("LTC", dest, atoms, false, c.rate, hStartup)
		if err != nil {
			t.Fatalf("at %d: %v", c.rate, err)
		}
		var tx struct{ Vsize uint64 }
		waitFor(t, "the send on the node", time.Minute, func() bool {
			return strings.Contains(nativeCtl(t, "ltc", "alpha", "getrawmempool"), txid)
		})
		nodeJSON(t, ltc.BipID, &tx, "getrawtransaction", txid, "true")
		nativeCtl(t, "ltc", "mine-alpha", "1")
		var w *CoinWallet
		waitFor(t, "the change", nativeCredit, func() bool {
			w, err = h.mgr.TradingCoinWallet("LTC")
			return err == nil && w.Total() < left-atoms && w.Available == w.Total() && w.Synced
		})
		fee := left - atoms - w.Total()
		left = w.Total()
		if got := float64(fee) / float64(tx.Vsize); math.Abs(got-float64(c.want)) > 1 {
			t.Errorf("asked for %d litoshi/vB: paid %.1f, want %d", c.rate, got, c.want)
		}
	}
}
