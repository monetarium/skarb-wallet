package libwallet

import "errors"

// WalletRepair is where core's BTC or LTC wallet stands with a repair: its
// files set aside and the wallet made again from the seed.
type WalletRepair int

const (
	RepairNone      WalletRepair = iota // nothing to offer; a wallet core did not load needs a restart
	RepairNotOpened                     // the wallet did not open: a repair is offered
	RepairStuck                         // it is open and its sync stands still: offered after a restart
	RepairRunning
	RepairScanning  // repaired in this run, and syncing
	RepairScanStuck // repaired in this run, and its sync stands still: only a restart helps
	RepairRestart   // synced since, but a match's own swap is not sent yet: core may send it only after a restart
)

// Refusals of a repair, for the UI to name.
var (
	// ErrTradingWalletInUse: another program holds the wallet's files, which
	// are not damaged; nothing was moved.
	ErrTradingWalletInUse = errors.New("trading_wallet_in_use")
	// ErrTradingWalletNotLoaded: core did not load the wallet; only a restart
	// loads it, with the swaps that need it.
	ErrTradingWalletNotLoaded = errors.New("trading_wallet_not_loaded")
	// ErrTradingRepairOrders: the wallet is open, and a repair would no longer
	// set the coins of its booked orders aside.
	ErrTradingRepairOrders = errors.New("trading_repair_open_orders")
	ErrTradingRepairSpace  = errors.New("trading_repair_no_space")
	// ErrTradingSwapUnsent refuses a send of a repaired wallet's coins while a
	// swap of the user's still needs them: core sets them aside at a login only.
	ErrTradingSwapUnsent = errors.New("trading_swap_unsent")
	// ErrTradingWalletNotOpened: the wallet's figures cannot be read.
	ErrTradingWalletNotOpened = errors.New("trading_wallet_not_opened")
)
