package solana

import (
	"context"
	"net/http"

	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"

	"neuroarb/internal/txgate"
)

// gatedRPC makes every submitting JSON-RPC method pass the transaction gate.
type gatedRPC struct {
	inner *rpc.Client
}

func newGatedClient(url string) *rpc.Client {
	return rpc.NewWithCustomRPCClient(gatedRPC{rpc.New(url)})
}

func (g gatedRPC) Close() error { return g.inner.Close() }

func checkMethod(method string) error {
	switch method {
	case "sendTransaction", "sendBundle":
		return txgate.Check()
	}
	return nil
}

func (g gatedRPC) CallForInto(ctx context.Context, out interface{}, method string, params []interface{}) error {
	if err := checkMethod(method); err != nil {
		return err
	}
	return g.inner.RPCCallForInto(ctx, out, method, params)
}

func (g gatedRPC) CallWithCallback(ctx context.Context, method string, params []interface{}, callback func(*http.Request, *http.Response) error) error {
	if err := checkMethod(method); err != nil {
		return err
	}
	return g.inner.RPCCallWithCallback(ctx, method, params, callback)
}

func (g gatedRPC) CallBatch(ctx context.Context, requests jsonrpc.RPCRequests) (jsonrpc.RPCResponses, error) {
	for _, r := range requests {
		if err := checkMethod(r.Method); err != nil {
			return nil, err
		}
	}
	return g.inner.RPCCallBatch(ctx, requests)
}
