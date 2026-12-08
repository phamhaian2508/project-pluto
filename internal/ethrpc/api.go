package ethrpc

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"sort"
	"sync"
	"time"

	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/phamhaian2508/project-pluto/internal/app"
	plutoconfig "github.com/phamhaian2508/project-pluto/internal/config"
)

var rpcChainID = big.NewInt(plutoconfig.EVMChainID)
var suggestedPriorityFee = new(big.Int).SetUint64(1_000_000_000) // 1 gwei

const (
	// CometBFT giới hạn số giao dịch trả về trong một trang mempool; dùng mức tối đa để tính nonce chờ.
	pendingNonceMempoolLimit = 100
	// Chờ ngắn để giao dịch nonce trước được chốt nếu MetaMask gửi giao dịch kế tiếp quá sớm.
	pendingNonceCommitWait   = 15 * time.Second
	transactionRetryInterval = 100 * time.Millisecond
)

type unconfirmedTxSource interface {
	UnconfirmedTxs(context.Context, *int) (*coretypes.ResultUnconfirmedTxs, error)
}

type EthAPI struct {
	app         *app.App
	broadcaster TxBroadcaster
	// Các khóa phân mảnh tuần tự hóa giao dịch cùng ví mà không phải giữ một map
	// địa chỉ ví tăng không giới hạn trong tiến trình RPC chạy lâu dài.
	sendLocks [64]sync.Mutex
}

type NetAPI struct {
	app *app.App
}
type Web3API struct{}

func (api *EthAPI) chainID() *big.Int {
	if api != nil && api.app != nil {
		return api.app.ChainID()
	}
	return new(big.Int).Set(rpcChainID)
}

func (api *NetAPI) Version() string {
	if api != nil && api.app != nil {
		return api.app.ChainID().String()
	}
	return rpcChainID.String()
}
func (*NetAPI) Listening() bool           { return true }
func (*NetAPI) PeerCount() hexutil.Uint   { return 0 }
func (*Web3API) ClientVersion() string    { return "pluto/v1" }
func (api *EthAPI) ChainId() *hexutil.Big { return (*hexutil.Big)(api.chainID()) }
func (api *EthAPI) BlockNumber() hexutil.Uint64 {
	return hexutil.Uint64(api.app.CurrentHeight())
}
func (api *EthAPI) GasPrice() *hexutil.Big {
	baseFee, err := api.app.NextBaseFeePerGas()
	if err != nil {
		baseFee = new(big.Int).Set(suggestedPriorityFee)
	}
	return (*hexutil.Big)(new(big.Int).Add(baseFee, suggestedPriorityFee))
}
func (api *EthAPI) MaxPriorityFeePerGas() *hexutil.Big {
	return (*hexutil.Big)(new(big.Int).Set(suggestedPriorityFee))
}
func (api *EthAPI) Syncing() bool              { return false }
func (api *EthAPI) Mining() bool               { return false }
func (api *EthAPI) Hashrate() hexutil.Uint64   { return 0 }
func (api *EthAPI) Accounts() []common.Address { return []common.Address{} }

// SendRawTransaction gửi nguyên byte giao dịch Ethereum vào mempool CometBFT
// và trả về mã băm giao dịch Ethereum sau khi CheckTx xử lý.
func (api *EthAPI) SendRawTransaction(ctx context.Context, raw hexutil.Bytes) (common.Hash, error) {
	if api.broadcaster == nil {
		return common.Hash{}, errors.New("transaction broadcasting is unavailable")
	}
	txHash := crypto.Keccak256Hash(raw)
	var tx *types.Transaction
	var sender common.Address
	var senderLock *sync.Mutex
	decoded := new(types.Transaction)
	if err := decoded.UnmarshalBinary(raw); err == nil && decoded.Protected() && decoded.ChainId().Cmp(api.chainID()) == 0 {
		if recovered, err := types.Sender(types.LatestSignerForChainID(api.chainID()), decoded); err == nil {
			tx = decoded
			sender = recovered
			senderLock = &api.sendLocks[int(sender[len(sender)-1])%len(api.sendLocks)]
			senderLock.Lock()
			defer senderLock.Unlock()
		}
	}
	attrs := []any{"tx_hash", txHash.Hex()}
	if tx != nil {
		attrs = append(attrs, "sender", sender.Hex(), "nonce", tx.Nonce(), "chain_id", tx.ChainId().String(), "tx_type", tx.Type())
	}
	slog.Info("eth_sendRawTransaction received", attrs...)

	// eth_sendRawTransaction nhận giao dịch đã ký ở ngoài node. Pluto giữ nguyên
	// bytes Ethereum và gửi chúng đến CometBFT; ở bước này CometBFT chỉ chạy CheckTx.
	result, err := api.broadcastWithNonceWait(ctx, raw, tx, sender)
	if err != nil {
		attrs := []any{"tx_hash", txHash.Hex(), "error", err}
		if tx != nil {
			attrs = append(attrs, "sender", sender.Hex(), "nonce", tx.Nonce())
		}
		slog.Error("eth_sendRawTransaction broadcast failed", attrs...)
		return common.Hash{}, fmt.Errorf("broadcast transaction: %w", err)
	}
	if result == nil {
		err := errors.New("CometBFT returned an empty broadcast response")
		slog.Error("eth_sendRawTransaction broadcast failed", "tx_hash", txHash.Hex(), "sender", sender.Hex(), "error", err)
		return common.Hash{}, fmt.Errorf("broadcast transaction: %w", err)
	}
	// Code != 0 nghĩa là mempool/CheckTx từ chối giao dịch. Code == 0 chỉ xác nhận
	// giao dịch được nhận vào mempool, KHÔNG khẳng định giao dịch đã vào block.
	if result.Code != 0 {
		if result.Log == "" {
			result.Log = fmt.Sprintf("CheckTx rejected transaction with code %d", result.Code)
		}
		attrs := []any{"tx_hash", txHash.Hex(), "code", result.Code, "log", result.Log}
		if tx != nil {
			attrs = append(attrs, "sender", sender.Hex(), "nonce", tx.Nonce())
		}
		slog.Error("eth_sendRawTransaction rejected by CheckTx", attrs...)
		return common.Hash{}, errors.New(result.Log)
	}
	slog.Info("eth_sendRawTransaction accepted by CheckTx", append(attrs, "code", result.Code)...)
	// Hash trả về là Ethereum transaction hash = Keccak256(raw transaction).
	return txHash, nil
}

// broadcastWithNonceWait xử lý trường hợp giao dịch nonce kế tiếp được gửi khi
// giao dịch nonce trước đã vào mempool nhưng chưa được Commit. CheckTx chỉ nhìn
// trạng thái đã Commit nên sẽ tạm từ chối giao dịch kế tiếp; nếu mempool của node
// có đủ chuỗi nonce đứng trước, chờ Commit rồi gửi lại giao dịch đã ký nguyên vẹn.
func (api *EthAPI) broadcastWithNonceWait(ctx context.Context, raw hexutil.Bytes, tx *types.Transaction, sender common.Address) (*coretypes.ResultBroadcastTx, error) {
	result, err := api.broadcaster.BroadcastTxSync(ctx, cmttypes.Tx(raw))
	if err != nil || result == nil || result.Code == 0 || !isNonceTooHigh(result.Log) {
		return result, err
	}
	if api.app == nil || tx == nil {
		return result, nil
	}

	committedNonce := api.app.Nonce(sender)
	if tx.Nonce() < committedNonce {
		return result, nil
	}
	if tx.Nonce() == committedNonce {
		// Giao dịch nonce trước có thể vừa được Commit sau khi CheckTx từ chối
		// lần đầu. Khi nonce đã đúng với trạng thái mới, gửi lại ngay.
		return api.broadcaster.BroadcastTxSync(ctx, cmttypes.Tx(raw))
	}
	pendingNonce, err := api.pendingNonce(ctx, sender)
	// Chỉ đợi khi mempool có chuỗi giao dịch liên tục đứng trước giao dịch này.
	// Nếu nonce bị nhảy cóc hoặc không có giao dịch trước đang chờ, trả lỗi gốc ngay.
	if err != nil || pendingNonce != tx.Nonce() {
		return result, nil
	}

	timer := time.NewTimer(pendingNonceCommitWait)
	defer timer.Stop()
	ticker := time.NewTicker(transactionRetryInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return result, nil
		case <-timer.C:
			return result, nil
		case <-ticker.C:
			committedNonce = api.app.Nonce(sender)
			if committedNonce > tx.Nonce() {
				// Một giao dịch khác đã dùng nonce này trong lúc chờ.
				return result, nil
			}
			if committedNonce == tx.Nonce() {
				return api.broadcaster.BroadcastTxSync(ctx, cmttypes.Tx(raw))
			}
			pendingNonce, err = api.pendingNonce(ctx, sender)
			if err != nil || pendingNonce != tx.Nonce() {
				// Giao dịch đứng trước đã rời mempool mà nonce vẫn chưa Commit.
				return result, nil
			}
		}
	}
}

func isNonceTooHigh(log string) bool {
	var got, want uint64
	_, err := fmt.Sscanf(log, "invalid nonce: got %d, want %d", &got, &want)
	return err == nil && got > want
}

func (api *EthAPI) pendingNonce(ctx context.Context, address common.Address) (uint64, error) {
	committedNonce := api.app.Nonce(address)
	source, ok := api.broadcaster.(unconfirmedTxSource)
	if !ok {
		// Broadcaster dùng trong các harness cũ có thể không cung cấp mempool.
		return committedNonce, nil
	}

	limit := pendingNonceMempoolLimit
	result, err := source.UnconfirmedTxs(ctx, &limit)
	if err != nil {
		return committedNonce, fmt.Errorf("read CometBFT mempool for pending nonce: %w", err)
	}
	if result == nil {
		return committedNonce, errors.New("CometBFT returned an empty mempool response")
	}
	// Nonce tài khoản có thể tăng trong lúc CometBFT trả snapshot mempool. Đọc lại
	// trạng thái đã Commit để giao dịch vừa được chốt và gỡ khỏi mempool không làm
	// RPC trả nhầm nonce cũ.
	if latestNonce := api.app.Nonce(address); latestNonce > committedNonce {
		committedNonce = latestNonce
	}
	if result.Total > len(result.Txs) {
		// UnconfirmedTxs không có phân trang; khi chỉ đọc được một phần mempool,
		// dùng nonce đã Commit thay vì suy đoán từ danh sách chưa đầy đủ.
		return committedNonce, nil
	}

	pending := make(map[uint64]struct{})
	signer := types.LatestSignerForChainID(api.chainID())
	for _, encoded := range result.Txs {
		tx := new(types.Transaction)
		if err := tx.UnmarshalBinary(encoded); err != nil || tx.ChainId().Cmp(api.chainID()) != 0 {
			continue
		}
		sender, err := types.Sender(signer, tx)
		if err != nil || sender != address || tx.Nonce() < committedNonce {
			continue
		}
		pending[tx.Nonce()] = struct{}{}
	}

	next := committedNonce
	for {
		if _, exists := pending[next]; !exists {
			// Đọc lại lần cuối vì block có thể Commit trong lúc quét trang mempool.
			if latestNonce := api.app.Nonce(address); latestNonce > next {
				next = latestNonce
				continue
			}
			return next, nil
		}
		if next == ^uint64(0) {
			return next, errors.New("pending nonce overflow")
		}
		next++
	}
}

type FeeHistoryResult struct {
	OldestBlock  *hexutil.Big     `json:"oldestBlock"`
	Reward       [][]*hexutil.Big `json:"reward,omitempty"`
	BaseFee      []*hexutil.Big   `json:"baseFeePerGas"`
	GasUsedRatio []float64        `json:"gasUsedRatio"`
}

func (api *EthAPI) FeeHistory(blockCount hexutil.Uint64, newestBlock gethrpc.BlockNumber, rewardPercentiles []float64) (*FeeHistoryResult, error) {
	count := uint64(blockCount)
	if count > 1024 {
		return nil, errors.New("block count exceeds maximum of 1024")
	}
	for i, percentile := range rewardPercentiles {
		if percentile < 0 || percentile > 100 || (i > 0 && percentile <= rewardPercentiles[i-1]) {
			return nil, errors.New("reward percentiles must be strictly increasing and between 0 and 100")
		}
	}
	newest, err := api.resolveBlockNumber(newestBlock)
	if err != nil {
		return nil, err
	}
	if count > newest+1 {
		count = newest + 1
	}
	oldest := newest + 1 - count
	response := &FeeHistoryResult{
		OldestBlock:  (*hexutil.Big)(new(big.Int).SetUint64(oldest)),
		BaseFee:      make([]*hexutil.Big, count+1),
		GasUsedRatio: make([]float64, count),
	}
	if len(rewardPercentiles) > 0 {
		response.Reward = make([][]*hexutil.Big, count)
	}
	for i := uint64(0); i < count; i++ {
		response.BaseFee[i] = (*hexutil.Big)(new(big.Int))
		block, found, err := api.app.EthereumBlockByNumber(oldest + i)
		if err != nil {
			return nil, err
		}
		if found {
			response.BaseFee[i] = (*hexutil.Big)(baseFeeOrZero(block))
		}
		if found && block.GasLimit > 0 {
			response.GasUsedRatio[i] = float64(block.GasUsed) / float64(block.GasLimit)
		}
		if len(rewardPercentiles) > 0 {
			rewards, err := api.blockPriorityFeePercentiles(block, found, rewardPercentiles)
			if err != nil {
				return nil, err
			}
			response.Reward[i] = rewards
		}
	}
	if count > 0 {
		next, err := api.app.BaseFeePerGasForBlock(newest + 1)
		if err != nil {
			return nil, err
		}
		response.BaseFee[count] = (*hexutil.Big)(next)
	} else if next, err := api.app.NextBaseFeePerGas(); err == nil {
		response.BaseFee[0] = (*hexutil.Big)(next)
	}
	return response, nil
}

type priorityFeeSample struct {
	tip *big.Int
	gas uint64
}

func (api *EthAPI) blockPriorityFeePercentiles(block *app.EthereumBlock, found bool, percentiles []float64) ([]*hexutil.Big, error) {
	result := make([]*hexutil.Big, len(percentiles))
	if !found || len(block.Transactions) == 0 {
		for i := range result {
			result[i] = (*hexutil.Big)(new(big.Int))
		}
		return result, nil
	}
	baseFee := baseFeeOrZero(block)
	samples := make([]priorityFeeSample, 0, len(block.Transactions))
	var totalGas uint64
	for _, hash := range block.Transactions {
		stored, found, err := api.app.EthereumTransactionByHash(hash)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		tx := new(types.Transaction)
		if err := tx.UnmarshalBinary(stored.Raw); err != nil {
			return nil, err
		}
		receipt, found, err := api.app.EthereumReceiptByHash(hash)
		if err != nil {
			return nil, err
		}
		if !found || receipt.GasUsed == 0 {
			continue
		}
		price := effectiveGasPrice(tx, baseFee)
		tip := new(big.Int).Sub(price, baseFee)
		if tip.Sign() < 0 {
			tip.SetInt64(0)
		}
		samples = append(samples, priorityFeeSample{tip: tip, gas: receipt.GasUsed})
		totalGas += receipt.GasUsed
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i].tip.Cmp(samples[j].tip) < 0 })
	for i, percentile := range percentiles {
		if totalGas == 0 {
			result[i] = (*hexutil.Big)(new(big.Int))
			continue
		}
		threshold := uint64(float64(totalGas) * percentile / 100)
		var seen uint64
		selected := new(big.Int)
		for _, sample := range samples {
			seen += sample.gas
			selected = sample.tip
			if seen >= threshold {
				break
			}
		}
		result[i] = (*hexutil.Big)(new(big.Int).Set(selected))
	}
	return result, nil
}

func baseFeeOrZero(block *app.EthereumBlock) *big.Int {
	if block == nil || block.BaseFeePerGas == nil {
		return new(big.Int)
	}
	return new(big.Int).Set(block.BaseFeePerGas)
}

func effectiveGasPrice(tx *types.Transaction, baseFee *big.Int) *big.Int {
	if tx.Type() == types.LegacyTxType || tx.Type() == types.AccessListTxType {
		return new(big.Int).Set(tx.GasPrice())
	}
	price := new(big.Int).Add(baseFee, tx.GasTipCap())
	if price.Cmp(tx.GasFeeCap()) > 0 {
		price.Set(tx.GasFeeCap())
	}
	return price
}

func (api *EthAPI) GetBalance(address common.Address, block *gethrpc.BlockNumberOrHash) (*hexutil.Big, error) {
	if err := api.requireLatest(block); err != nil {
		return nil, err
	}
	return (*hexutil.Big)(api.app.Balance(address)), nil
}

func (api *EthAPI) GetTransactionCount(ctx context.Context, address common.Address, block *gethrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if err := api.requireLatest(block); err != nil {
		return 0, err
	}
	if block != nil {
		if number, ok := block.Number(); ok && number == gethrpc.PendingBlockNumber {
			nonce, err := api.pendingNonce(ctx, address)
			if err != nil {
				return 0, err
			}
			return hexutil.Uint64(nonce), nil
		}
	}
	return hexutil.Uint64(api.app.Nonce(address)), nil
}

func (api *EthAPI) GetCode(address common.Address, block *gethrpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if err := api.requireLatest(block); err != nil {
		return nil, err
	}
	return hexutil.Bytes(api.app.Code(address)), nil
}

func (api *EthAPI) GetStorageAt(address common.Address, slot common.Hash, block *gethrpc.BlockNumberOrHash) (common.Hash, error) {
	if err := api.requireLatest(block); err != nil {
		return common.Hash{}, err
	}
	return api.app.Storage(address, slot), nil
}

func (api *EthAPI) GetBlockByNumber(number gethrpc.BlockNumber, fullTransactions bool) (map[string]any, error) {
	resolved, err := api.resolveBlockNumber(number)
	if err != nil {
		return nil, err
	}
	block, found, err := api.app.EthereumBlockByNumber(resolved)
	if err != nil {
		return nil, err
	}
	if !found && resolved == 0 {
		block = api.genesisBlock()
		found = true
	}
	if !found {
		return nil, nil
	}
	return api.rpcBlock(block, fullTransactions)
}

func (api *EthAPI) GetBlockByHash(hash common.Hash, fullTransactions bool) (map[string]any, error) {
	block, found, err := api.app.EthereumBlockByHash(hash)
	if err != nil {
		return nil, err
	}
	if !found {
		if genesis := api.genesisBlock(); hash == genesis.Hash {
			block = genesis
			found = true
		}
	}
	if !found {
		return nil, nil
	}
	return api.rpcBlock(block, fullTransactions)
}

func (api *EthAPI) GetBlockTransactionCountByNumber(number gethrpc.BlockNumber) (*hexutil.Uint64, error) {
	block, err := api.GetBlockByNumber(number, false)
	if err != nil || block == nil {
		return nil, err
	}
	count := hexutil.Uint64(len(block["transactions"].([]any)))
	return &count, nil
}

func (api *EthAPI) GetBlockTransactionCountByHash(hash common.Hash) (*hexutil.Uint64, error) {
	block, found, err := api.app.EthereumBlockByHash(hash)
	if err != nil || !found {
		return nil, err
	}
	count := hexutil.Uint64(len(block.Transactions))
	return &count, nil
}

func (api *EthAPI) GetTransactionByHash(hash common.Hash) (*RPCTransaction, error) {
	stored, found, err := api.app.EthereumTransactionByHash(hash)
	if err != nil || !found {
		return nil, err
	}
	transaction, err := decodeRPCTransaction(stored, api.chainID())
	if err != nil {
		return nil, err
	}
	block, found, err := api.app.EthereumBlockByNumber(stored.BlockNumber)
	if err != nil {
		return nil, err
	}
	if found {
		var decoded types.Transaction
		if err := decoded.UnmarshalBinary(stored.Raw); err != nil {
			return nil, err
		}
		transaction.GasPrice = (*hexutil.Big)(effectiveGasPrice(&decoded, baseFeeOrZero(block)))
	}
	return transaction, nil
}

func (api *EthAPI) GetTransactionByBlockHashAndIndex(hash common.Hash, index hexutil.Uint64) (*RPCTransaction, error) {
	block, found, err := api.app.EthereumBlockByHash(hash)
	if err != nil || !found || uint64(index) >= uint64(len(block.Transactions)) {
		return nil, err
	}
	return api.GetTransactionByHash(block.Transactions[index])
}

func (api *EthAPI) GetTransactionByBlockNumberAndIndex(number gethrpc.BlockNumber, index hexutil.Uint64) (*RPCTransaction, error) {
	resolved, err := api.resolveBlockNumber(number)
	if err != nil {
		return nil, err
	}
	block, found, err := api.app.EthereumBlockByNumber(resolved)
	if err != nil || !found || uint64(index) >= uint64(len(block.Transactions)) {
		return nil, err
	}
	return api.GetTransactionByHash(block.Transactions[index])
}

func (api *EthAPI) GetTransactionReceipt(hash common.Hash) (map[string]any, error) {
	receipt, found, err := api.app.EthereumReceiptByHash(hash)
	if err != nil || !found {
		return nil, err
	}
	transaction, found, err := api.app.EthereumTransactionByHash(hash)
	if err != nil || !found {
		return nil, err
	}
	var decoded types.Transaction
	if err := decoded.UnmarshalBinary(transaction.Raw); err != nil {
		return nil, err
	}
	block, found, err := api.app.EthereumBlockByNumber(receipt.BlockNumber)
	if err != nil {
		return nil, err
	}
	baseFee := new(big.Int)
	if found {
		baseFee = baseFeeOrZero(block)
	}
	var contractAddress any
	if receipt.ContractAddress != (common.Address{}) {
		contractAddress = receipt.ContractAddress
	}
	logs := receipt.Logs
	if logs == nil {
		logs = []*types.Log{}
	}
	return map[string]any{
		"transactionHash":   receipt.TransactionHash,
		"transactionIndex":  hexutil.Uint64(receipt.TransactionIndex),
		"blockHash":         receipt.BlockHash,
		"blockNumber":       hexutil.Uint64(receipt.BlockNumber),
		"from":              receipt.From,
		"to":                receipt.To,
		"cumulativeGasUsed": hexutil.Uint64(receipt.CumulativeGasUsed),
		"gasUsed":           hexutil.Uint64(receipt.GasUsed),
		"contractAddress":   contractAddress,
		"logs":              logs,
		"logsBloom":         receipt.LogsBloom,
		"status":            hexutil.Uint64(receipt.Status),
		"type":              hexutil.Uint64(decoded.Type()),
		"effectiveGasPrice": (*hexutil.Big)(effectiveGasPrice(&decoded, baseFee)),
	}, nil
}

func (api *EthAPI) Call(_ context.Context, args TransactionArgs, block *gethrpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if err := api.requireLatest(block); err != nil {
		return nil, err
	}
	baseFee, err := api.app.CurrentBaseFeePerGas()
	if err != nil {
		return nil, err
	}
	// eth_call mô phỏng trên trạng thái đã commit, không phát giao dịch và không ghi DB.
	result, err := api.app.Call(args.callArgs(baseFee))
	if err != nil {
		return nil, err
	}
	if result.Err != nil {
		return nil, &revertError{cause: result.Err, data: result.RevertData}
	}
	return hexutil.Bytes(result.ReturnData), nil
}

func (api *EthAPI) EstimateGas(_ context.Context, args TransactionArgs, block *gethrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if err := api.requireLatest(block); err != nil {
		return 0, err
	}
	baseFee, err := api.app.CurrentBaseFeePerGas()
	if err != nil {
		return 0, err
	}
	gas, err := api.app.EstimateGas(args.callArgs(baseFee))
	return hexutil.Uint64(gas), err
}

type TransactionArgs struct {
	From                 *common.Address   `json:"from"`
	To                   *common.Address   `json:"to"`
	Gas                  *hexutil.Uint64   `json:"gas"`
	GasPrice             *hexutil.Big      `json:"gasPrice"`
	MaxFeePerGas         *hexutil.Big      `json:"maxFeePerGas"`
	MaxPriorityFeePerGas *hexutil.Big      `json:"maxPriorityFeePerGas"`
	Value                *hexutil.Big      `json:"value"`
	Data                 *hexutil.Bytes    `json:"data"`
	Input                *hexutil.Bytes    `json:"input"`
	AccessList           *types.AccessList `json:"accessList"`
}

func (args TransactionArgs) callArgs(baseFee *big.Int) app.CallArgs {
	var from common.Address
	if args.From != nil {
		from = *args.From
	}
	var gas uint64
	if args.Gas != nil {
		gas = uint64(*args.Gas)
	}
	gasPrice := new(big.Int)
	if args.GasPrice != nil {
		gasPrice.Set((*big.Int)(args.GasPrice))
	} else if args.MaxFeePerGas != nil {
		gasPrice.Set(baseFee)
		if args.MaxPriorityFeePerGas != nil {
			gasPrice.Add(gasPrice, (*big.Int)(args.MaxPriorityFeePerGas))
		}
		if gasPrice.Cmp((*big.Int)(args.MaxFeePerGas)) > 0 {
			gasPrice.Set((*big.Int)(args.MaxFeePerGas))
		}
	}
	value := new(big.Int)
	if args.Value != nil {
		value.Set((*big.Int)(args.Value))
	}
	data := args.Data
	if args.Input != nil {
		data = args.Input
	}
	var accessList types.AccessList
	if args.AccessList != nil {
		accessList = *args.AccessList
	}
	return app.CallArgs{From: from, To: args.To, Gas: gas, GasPrice: gasPrice, Value: value, Data: common.CopyBytes(*dataOrEmpty(data)), AccessList: accessList}
}

func dataOrEmpty(data *hexutil.Bytes) *hexutil.Bytes {
	if data != nil {
		return data
	}
	empty := hexutil.Bytes{}
	return &empty
}

type RPCTransaction struct {
	BlockHash            *common.Hash    `json:"blockHash"`
	BlockNumber          *hexutil.Uint64 `json:"blockNumber"`
	From                 common.Address  `json:"from"`
	Gas                  hexutil.Uint64  `json:"gas"`
	GasPrice             *hexutil.Big    `json:"gasPrice"`
	MaxFeePerGas         *hexutil.Big    `json:"maxFeePerGas,omitempty"`
	MaxPriorityFeePerGas *hexutil.Big    `json:"maxPriorityFeePerGas,omitempty"`
	Hash                 common.Hash     `json:"hash"`
	Input                hexutil.Bytes   `json:"input"`
	Nonce                hexutil.Uint64  `json:"nonce"`
	To                   *common.Address `json:"to"`
	TransactionIndex     *hexutil.Uint64 `json:"transactionIndex"`
	Value                *hexutil.Big    `json:"value"`
	Type                 hexutil.Uint64  `json:"type"`
	ChainID              *hexutil.Big    `json:"chainId,omitempty"`
	V                    *hexutil.Big    `json:"v"`
	R                    *hexutil.Big    `json:"r"`
	S                    *hexutil.Big    `json:"s"`
}

func decodeRPCTransaction(stored *app.EthereumTransaction, chainID *big.Int) (*RPCTransaction, error) {
	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(stored.Raw); err != nil {
		return nil, err
	}
	from, err := types.Sender(types.LatestSignerForChainID(chainID), &transaction)
	if err != nil {
		return nil, err
	}
	v, r, s := transaction.RawSignatureValues()
	blockNumber := hexutil.Uint64(stored.BlockNumber)
	index := hexutil.Uint64(stored.TransactionIndex)
	blockHash := stored.BlockHash
	result := &RPCTransaction{
		BlockHash: &blockHash, BlockNumber: &blockNumber, TransactionIndex: &index,
		From: from, Gas: hexutil.Uint64(transaction.Gas()), GasPrice: (*hexutil.Big)(transaction.GasPrice()),
		Hash: transaction.Hash(), Input: transaction.Data(), Nonce: hexutil.Uint64(transaction.Nonce()),
		To: transaction.To(), Value: (*hexutil.Big)(transaction.Value()), Type: hexutil.Uint64(transaction.Type()),
		ChainID: (*hexutil.Big)(transaction.ChainId()), V: (*hexutil.Big)(v), R: (*hexutil.Big)(r), S: (*hexutil.Big)(s),
	}
	if transaction.Type() != types.LegacyTxType && transaction.Type() != types.AccessListTxType {
		result.MaxFeePerGas = (*hexutil.Big)(transaction.GasFeeCap())
		result.MaxPriorityFeePerGas = (*hexutil.Big)(transaction.GasTipCap())
	}
	return result, nil
}

func (api *EthAPI) rpcBlock(block *app.EthereumBlock, fullTransactions bool) (map[string]any, error) {
	transactions := make([]any, 0, len(block.Transactions))
	for _, hash := range block.Transactions {
		if !fullTransactions {
			transactions = append(transactions, hash)
			continue
		}
		transaction, err := api.GetTransactionByHash(hash)
		if err != nil {
			return nil, err
		}
		transactions = append(transactions, transaction)
	}
	zeroHash := common.Hash{}
	return map[string]any{
		"number": hexutil.Uint64(block.Number), "hash": block.Hash, "parentHash": block.ParentHash,
		"nonce": types.BlockNonce{}, "sha3Uncles": zeroHash, "logsBloom": block.LogsBloom,
		"transactionsRoot": zeroHash, "stateRoot": block.StateRoot, "receiptsRoot": zeroHash,
		"mixHash": zeroHash,
		"miner":   block.Coinbase, "difficulty": (*hexutil.Big)(new(big.Int)), "totalDifficulty": (*hexutil.Big)(new(big.Int)),
		"extraData": hexutil.Bytes{}, "size": hexutil.Uint64(0), "gasLimit": hexutil.Uint64(block.GasLimit),
		"gasUsed": hexutil.Uint64(block.GasUsed), "timestamp": hexutil.Uint64(block.Timestamp),
		"transactions": transactions, "uncles": []common.Hash{}, "baseFeePerGas": (*hexutil.Big)(baseFeeOrZero(block)),
	}, nil
}

func (api *EthAPI) genesisBlock() *app.EthereumBlock {
	// cố định theo GenesisAppHash thay vì CurrentAppHash để block 0 không đổi khi chain tiến thêm
	stateRoot := api.app.GenesisAppHash()
	return &app.EthereumBlock{
		Number: 0, Hash: crypto.Keccak256Hash([]byte("pluto-genesis-v1"), stateRoot.Bytes()),
		GasLimit: 30000000, StateRoot: stateRoot, Transactions: []common.Hash{},
	}
}

func (api *EthAPI) resolveBlockNumber(number gethrpc.BlockNumber) (uint64, error) {
	switch number {
	case gethrpc.LatestBlockNumber, gethrpc.PendingBlockNumber, gethrpc.SafeBlockNumber, gethrpc.FinalizedBlockNumber:
		return api.app.CurrentHeight(), nil
	case gethrpc.EarliestBlockNumber:
		return 0, nil
	default:
		if number < 0 {
			return 0, fmt.Errorf("unsupported block tag %s", number)
		}
		return uint64(number), nil
	}
}

func (api *EthAPI) requireLatest(block *gethrpc.BlockNumberOrHash) error {
	if block == nil {
		return nil
	}
	if number, ok := block.Number(); ok {
		switch number {
		case gethrpc.LatestBlockNumber, gethrpc.PendingBlockNumber, gethrpc.SafeBlockNumber, gethrpc.FinalizedBlockNumber:
			return nil
		}
		resolved, err := api.resolveBlockNumber(number)
		if err != nil {
			return err
		}
		// Pluto currently retains only the committed head state for state queries.
		// Wallets may still send a recently cached block number while estimating
		// or preparing a transaction. For an older block, serve the current head
		// snapshot (the state these read methods use) instead of making MetaMask
		// fail with an opaque internal JSON-RPC error. Do not reinterpret a future
		// block number as the head.
		if resolved > api.app.CurrentHeight() {
			return fmt.Errorf("state at future block %d is not available (head %d)", resolved, api.app.CurrentHeight())
		}
		return nil
	}
	if hash, ok := block.Hash(); ok {
		head := api.app.CurrentHeight()
		if head == 0 {
			if hash != api.genesisBlock().Hash {
				return errors.New("historical state is not available")
			}
			return nil
		}
		latest, found, err := api.app.EthereumBlockByNumber(head)
		if err != nil {
			return err
		}
		if !found || latest.Hash != hash {
			return errors.New("historical state is not available")
		}
	}
	return nil
}

type revertError struct {
	cause error
	data  []byte
}

func (err *revertError) Error() string {
	if errors.Is(err.cause, vm.ErrExecutionReverted) {
		return "execution reverted"
	}
	return err.cause.Error()
}
func (*revertError) ErrorCode() int     { return 3 }
func (err *revertError) ErrorData() any { return "0x" + hex.EncodeToString(err.data) }
