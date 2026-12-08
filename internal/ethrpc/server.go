package ethrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	coretypes "github.com/cometbft/cometbft/rpc/core/types"
	cmttypes "github.com/cometbft/cometbft/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/phamhaian2508/project-pluto/internal/app"
)

type TxBroadcaster interface {
	BroadcastTxSync(context.Context, cmttypes.Tx) (*coretypes.ResultBroadcastTx, error)
}

type Server struct {
	rpc      *gethrpc.Server
	http     *http.Server
	listener net.Listener
}

func New(application *app.App, broadcasters ...TxBroadcaster) (*Server, error) {
	// Broadcaster là cầu nối đi ra CometBFT. RPC không tự đưa giao dịch vào block;
	// nó chỉ gửi bytes đến CometBFT, còn CometBFT quyết định đề xuất/đồng thuận block.
	var broadcaster TxBroadcaster
	if len(broadcasters) > 0 {
		broadcaster = broadcasters[0]
	}
	rpcServer := gethrpc.NewServer()
	services := []struct {
		name string
		api  any
	}{
		// Tên service tạo namespace JSON-RPC: eth_*, pluto_*, net_*, web3_*.
		{"eth", &EthAPI{app: application, broadcaster: broadcaster}},
		{"pluto", &PlutoAPI{app: application}},
		{"net", &NetAPI{app: application}},
		{"web3", &Web3API{}},
	}
	for _, service := range services {
		if err := rpcServer.RegisterName(service.name, service.api); err != nil {
			rpcServer.Stop()
			return nil, fmt.Errorf("register %s JSON-RPC service: %w", service.name, err)
		}
	}
	return &Server{rpc: rpcServer}, nil
}

func (s *Server) Handler() http.Handler { return s.HTTPHandler() }

func (s *Server) HTTPHandler() http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		// CORS phục vụ ví/trình duyệt (ví dụ Remix/MetaMask); đây không phải xác thực.
		response.Header().Set("Access-Control-Allow-Origin", "*")
		response.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		response.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Requested-With")
		response.Header().Set("Access-Control-Max-Age", "600")
		if request.Header.Get("Access-Control-Request-Private-Network") == "true" {
			response.Header().Set("Access-Control-Allow-Private-Network", "true")
		}
		if request.Method == http.MethodOptions {
			slog.Info("Ethereum JSON-RPC browser preflight",
				"origin", request.Header.Get("Origin"),
				"requested_method", request.Header.Get("Access-Control-Request-Method"),
				"requested_headers", request.Header.Get("Access-Control-Request-Headers"),
				"private_network", request.Header.Get("Access-Control-Request-Private-Network"),
			)
			response.WriteHeader(http.StatusNoContent)
			return
		}

		methods, requestIDs := inspectJSONRPCRequest(request)
		observed := &rpcResponseObserver{ResponseWriter: response}
		started := time.Now()
		// Bộ JSON-RPC của go-ethereum phân tích method/params rồi gọi method Go tương ứng.
		s.rpc.ServeHTTP(observed, request)

		errors := inspectJSONRPCResponse(observed.body)
		isTransactionSubmission := false
		for _, method := range methods {
			if method == "eth_sendRawTransaction" {
				isTransactionSubmission = true
				break
			}
		}
		statusCode := observed.statusCode()
		if !isTransactionSubmission && len(errors) == 0 && statusCode < http.StatusBadRequest {
			return
		}

		attrs := []any{
			"methods", strings.Join(methods, ","),
			"request_ids", strings.Join(requestIDs, ","),
			"origin", request.Header.Get("Origin"),
			"remote_addr", request.RemoteAddr,
			"http_status", statusCode,
			"duration_ms", time.Since(started).Milliseconds(),
		}
		if len(errors) > 0 {
			for _, rpcErr := range errors {
				errorAttrs := append(append([]any(nil), attrs...), "rpc_error_code", rpcErr.Code, "rpc_error", rpcErr.Message)
				slog.Error("Ethereum JSON-RPC request failed", errorAttrs...)
			}
			return
		}
		if statusCode >= http.StatusBadRequest {
			slog.Error("Ethereum JSON-RPC HTTP request failed", append(attrs, "http_response", string(observed.body))...)
			return
		}
		slog.Info("Ethereum JSON-RPC transaction submission returned", attrs...)
	})
}

const (
	maxObservedJSONRPCRequestBytes  = 1 << 20
	maxObservedJSONRPCResponseBytes = 64 << 10
)

type jsonRPCRequestInfo struct {
	Method string          `json:"method"`
	ID     json.RawMessage `json:"id"`
}

type jsonRPCErrorInfo struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonRPCResponseInfo struct {
	Error *jsonRPCErrorInfo `json:"error"`
}

// inspectJSONRPCRequest records only method names and IDs. It deliberately does
// not log params because eth_sendRawTransaction contains a signed transaction.
func inspectJSONRPCRequest(request *http.Request) ([]string, []string) {
	if request.Body == nil {
		return nil, nil
	}
	body, _ := io.ReadAll(io.LimitReader(request.Body, maxObservedJSONRPCRequestBytes))
	request.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), request.Body))

	var requests []jsonRPCRequestInfo
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	if bytes.TrimSpace(body)[0] == '[' {
		if err := json.Unmarshal(body, &requests); err != nil {
			return nil, nil
		}
	} else {
		var single jsonRPCRequestInfo
		if err := json.Unmarshal(body, &single); err != nil {
			return nil, nil
		}
		requests = []jsonRPCRequestInfo{single}
	}

	methods := make([]string, 0, len(requests))
	requestIDs := make([]string, 0, len(requests))
	for _, rpcRequest := range requests {
		if rpcRequest.Method != "" {
			methods = append(methods, rpcRequest.Method)
		}
		if len(rpcRequest.ID) > 0 {
			requestIDs = append(requestIDs, string(rpcRequest.ID))
		}
	}
	return methods, requestIDs
}

func inspectJSONRPCResponse(body []byte) []*jsonRPCErrorInfo {
	if len(body) == 0 || len(body) > maxObservedJSONRPCResponseBytes {
		return nil
	}
	trimmedBody := bytes.TrimSpace(body)
	if len(trimmedBody) == 0 {
		return nil
	}
	var responses []jsonRPCResponseInfo
	if trimmedBody[0] == '[' {
		if err := json.Unmarshal(trimmedBody, &responses); err != nil {
			return nil
		}
	} else {
		var single jsonRPCResponseInfo
		if err := json.Unmarshal(trimmedBody, &single); err != nil {
			return nil
		}
		responses = []jsonRPCResponseInfo{single}
	}
	errors := make([]*jsonRPCErrorInfo, 0, len(responses))
	for _, rpcResponse := range responses {
		if rpcResponse.Error != nil {
			errors = append(errors, rpcResponse.Error)
		}
	}
	return errors
}

type rpcResponseObserver struct {
	http.ResponseWriter
	body   []byte
	status int
}

func (observer *rpcResponseObserver) WriteHeader(statusCode int) {
	if observer.status == 0 {
		observer.status = statusCode
	}
	observer.ResponseWriter.WriteHeader(statusCode)
}

func (observer *rpcResponseObserver) Write(body []byte) (int, error) {
	remaining := maxObservedJSONRPCResponseBytes - len(observer.body)
	if remaining > 0 {
		if len(body) > remaining {
			observer.body = append(observer.body, body[:remaining]...)
		} else {
			observer.body = append(observer.body, body...)
		}
	}
	return observer.ResponseWriter.Write(body)
}

func (observer *rpcResponseObserver) statusCode() int {
	if observer.status == 0 {
		return http.StatusOK
	}
	return observer.status
}

func (observer *rpcResponseObserver) Unwrap() http.ResponseWriter {
	return observer.ResponseWriter
}

func (observer *rpcResponseObserver) Flush() {
	if flusher, ok := observer.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (s *Server) Start(address string) error {
	if s.listener != nil {
		return errors.New("Ethereum JSON-RPC server already started")
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	s.listener = listener
	s.http = &http.Server{Handler: s.Handler()}
	go func() {
		_ = s.http.Serve(listener)
	}()
	return nil
}

func (s *Server) Close(ctx context.Context) error {
	s.rpc.Stop()
	if s.http == nil {
		return nil
	}
	return s.http.Shutdown(ctx)
}
