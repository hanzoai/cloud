package zoo

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// poaiPrecompile is the address that mints for settled Proof-of-AI claims.
	poaiPrecompile = "0x0300000000000000000000000000000000000000"
	// creditedTopic names its log: Credited(claim, user, provider, userWei, providerWei).
	creditedTopic = "0x4d241bc0db1312c4f937e5b022747d731bb51e48d47cff8adb0cdc38d0291e9b"
	// anchorBlocks is how far back from the head settled claims are read.
	anchorBlocks = 256
	// maxAnchors is the most claims one answer lists.
	maxAnchors = 256
)

type chainLog struct {
	Topics    []string `json:"topics"`
	Data      string   `json:"data"`
	Block     string   `json:"blockNumber"`
	Timestamp string   `json:"blockTimestamp"`
	Tx        string   `json:"transactionHash"`
	Removed   bool     `json:"removed"`
}

// anchors reads the newest settled Proof-of-AI claims from the chain's own
// logs, newest first.
func (c *cachedChainSource) anchors(ctx context.Context, chain *ChainNetworkState) ([]PoAIAnchor, error) {
	from := uint64(0)
	if chain.Height >= anchorBlocks {
		from = chain.Height - anchorBlocks + 1
	}
	ask, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "eth_getLogs",
		"params": []any{map[string]any{
			"fromBlock": "0x" + strconv.FormatUint(from, 16),
			"toBlock":   "latest",
			"address":   poaiPrecompile,
			"topics":    []string{creditedTopic},
		}},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.rpc, bytes.NewReader(ask))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("chain logs HTTP %d", resp.StatusCode)
	}
	var reply struct {
		Result []chainLog `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxChainStateBytes)).Decode(&reply); err != nil {
		return nil, fmt.Errorf("chain logs decode: %w", err)
	}
	if reply.Error != nil {
		return nil, fmt.Errorf("chain logs: %s", reply.Error.Message)
	}
	out := []PoAIAnchor{}
	for _, l := range slices.Backward(reply.Result) {
		if len(out) == maxAnchors {
			break
		}
		if l.Removed || len(l.Topics) == 0 || !strings.EqualFold(l.Topics[0], creditedTopic) {
			continue
		}
		a, err := l.anchor()
		if err != nil {
			return nil, err
		}
		a.ChainID = chain.ChainID
		out = append(out, a)
	}
	return out, nil
}

func (l chainLog) anchor() (PoAIAnchor, error) {
	data, err := hex.DecodeString(strings.TrimPrefix(l.Data, "0x"))
	if err != nil || len(data) != 64 || len(l.Topics) != 4 || len(l.Topics[2]) != 66 || len(l.Topics[3]) != 66 {
		return PoAIAnchor{}, fmt.Errorf("malformed Credited log in %s", l.Tx)
	}
	block, err := strconv.ParseUint(l.Block, 0, 64)
	if err != nil {
		return PoAIAnchor{}, fmt.Errorf("block of %s: %w", l.Tx, err)
	}
	a := PoAIAnchor{
		Claim:       l.Topics[1],
		Block:       block,
		Tx:          l.Tx,
		User:        "0x" + l.Topics[2][26:],
		Provider:    "0x" + l.Topics[3][26:],
		UserWei:     new(big.Int).SetBytes(data[:32]).String(),
		ProviderWei: new(big.Int).SetBytes(data[32:]).String(),
	}
	if at, err := strconv.ParseInt(l.Timestamp, 0, 64); err == nil {
		a.SettledAt = time.Unix(at, 0).UTC().Format(time.RFC3339)
	}
	return a, nil
}
