package contractinterface

const DirPathDelimiter = "-"

const BalancePrefix = "a" + DirPathDelimiter
const ObservedPrefix = "o" + DirPathDelimiter
const UtxoPrefix = "u" + DirPathDelimiter
const UtxoRegistryKey = "r"
const UtxoLastIdKey = "i"
const TxSpendsRegistryKey = "p"
const TxSpendsPrefix = "d" + DirPathDelimiter
const SupplyKey = "s"

const LastHeightKey = "h"

// PruneFloorKey is the lowest BTC block height whose header the contract still
// holds (decimal string). A spend mined below it can no longer be proven.
const PruneFloorKey = "pf"

// PausedKey is "1" while the owner has paused the contract (constants.PausedKey).
// map, unmap, transfer and the vault ops are refused while it is set.
const PausedKey = "paused"

// TheftHaltKey is "1" once the contract itself stopped the vault after a proven theft
// (constants.BtcTheftHaltKey), until the owner clears it.
const TheftHaltKey = "th"

// AbandonedSweepPrefix ("sa-"+txid) marks a migration sweep the contract wrote
// off with abandonSweep (constants.AbandonedSweepPrefix). If it confirms anyway,
// confirmSpend settles it.
const AbandonedSweepPrefix = "sa" + DirPathDelimiter

// RefundablePrefix ("rf-"+btc address) holds the sats a deposit swap refunded
// to that Bitcoin address's Magi account, waiting for sendHome
// (constants.RefundablePrefix). Decimal string; absent when nothing is waiting.
const RefundablePrefix = "rf" + DirPathDelimiter

// SenderPendingPrefix ("sph-"+txid:vout) marks a held deposit waiting for a
// proof of its sender (SENDER-REFUND-1, constants.SenderPendingPrefix):
// proveSender sends it home to the sending address.
const SenderPendingPrefix = "sph" + DirPathDelimiter

// RefundHoldPrefix ("rh-"+txid:vout) holds the sats of a held deposit
// (constants.RefundHoldPrefix). Without a "sph-" record it was paid to a replaced
// vault: once its coin is swept, the same map again credits it.
const RefundHoldPrefix = "rh" + DirPathDelimiter

const PrimaryPublicKeyStateKey = "pubkey"
const BackupPublicKeyStateKey = "backupkey"

// ---------------------------------------------------------------------------
// BTC vault-rotation-v2 (must stay byte-identical to the contract's
// btc-mapping-contract/contract/constants: a mismatch silently reads the wrong
// state key and the rotation driver goes blind).
// ---------------------------------------------------------------------------

// VaultRegistryKey holds the packed vault-generation registry (the "v" list).
// Absent/empty on a non-vault contract and on a pre-rotation deploy — the
// rotation driver treats both as "nothing to do".
const VaultRegistryKey = "v"

// VaultActiveGenKey holds the generation receiving new deposits (4-byte BE).
const VaultActiveGenKey = "va"

// MigrationSweepPrefix keys the per-sweep migration record ("ms-<txid>"). Its
// presence means a migration sweep is in flight and not yet settled.
const MigrationSweepPrefix = "ms" + DirPathDelimiter

// SpendGroupPrefix keys a re-driven sweep's spend group ("g-<smallest input id>").
// The contract writes it on the first re-drive, so its presence means the sweep
// has been re-driven at least once.
const SpendGroupPrefix = "g" + DirPathDelimiter

// PendingUnmapPrefix keys the per-unmap record ("us-<txid>", delete-at-confirm).
const PendingUnmapPrefix = "us" + DirPathDelimiter
