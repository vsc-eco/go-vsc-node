package main

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"vsc-node/cmd/mapping-bot/chain"
	"vsc-node/cmd/mapping-bot/mapper"

	"github.com/stretchr/testify/assert"
)

// tipChainClient is a noopChainClient with a settable tip height.
type tipChainClient struct {
	noopChainClient
	tip uint64
	err error
}

func (c *tipChainClient) GetTipHeight() (uint64, error) {
	if c.err != nil {
		return 0, c.err
	}
	return c.tip, nil
}

func standbyTestBot(client chain.BlockchainClient) *mapper.Bot {
	return &mapper.Bot{
		L:     slog.New(slog.DiscardHandler),
		Chain: &chain.ChainConfig{Name: "btc", AssetSymbol: "BTC", Client: client},
	}
}

// BOT-STANDBY-1: the delay is what keeps a standby's RC spend near zero while the
// primary is healthy — it lets the primary map first, so the standby finds the
// output already observed and submits nothing.
func TestStandbyHolds(t *testing.T) {
	tests := []struct {
		name        string
		delay       uint64
		blockHeight uint64
		tip         uint64
		tipErr      error
		want        bool
	}{
		{
			name:        "an ordinary bot never holds",
			delay:       0,
			blockHeight: 100,
			tip:         100,
			want:        false,
		},
		{
			name:        "at the tip, a standby holds",
			delay:       1,
			blockHeight: 100,
			tip:         100,
			want:        true,
		},
		{
			name:        "one block behind the tip satisfies a delay of 1",
			delay:       1,
			blockHeight: 99,
			tip:         100,
			want:        false,
		},
		{
			name:        "one block behind does not satisfy a delay of 2",
			delay:       2,
			blockHeight: 99,
			tip:         100,
			want:        true,
		},
		{
			name:        "well behind the tip, a standby catches up without delay",
			delay:       1,
			blockHeight: 50,
			tip:         100,
			want:        false,
		},
		{
			name:        "an unreadable tip holds, rather than racing the primary blind",
			delay:       1,
			blockHeight: 50,
			tip:         100,
			tipErr:      errors.New("chain api unreachable"),
			want:        true,
		},
		{
			name:        "an unreadable tip on an ordinary bot changes nothing",
			delay:       0,
			blockHeight: 50,
			tipErr:      errors.New("chain api unreachable"),
			want:        false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bot := standbyTestBot(&tipChainClient{tip: tc.tip, err: tc.tipErr})
			var lastLog time.Time
			assert.Equal(t, tc.want, standbyHolds(bot, tc.delay, tc.blockHeight, &lastLog))
		})
	}
}

// The hold log is rate limited, so a standby holding on every cycle does not fill
// the log with one line per cycle for days.
func TestStandbyHolds_LogIsRateLimited(t *testing.T) {
	bot := standbyTestBot(&tipChainClient{tip: 100})
	lastLog := time.Now()
	before := lastLog
	assert.True(t, standbyHolds(bot, 1, 100, &lastLog))
	assert.Equal(t, before, lastLog, "a hold inside the log window does not re-log")

	lastLog = time.Now().Add(-2 * time.Minute)
	assert.True(t, standbyHolds(bot, 1, 100, &lastLog))
	assert.True(t, lastLog.After(before), "a hold past the window logs again")
}
