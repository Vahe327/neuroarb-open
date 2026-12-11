package ton

import (
	"context"
	"time"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/ton"

	"neuroarb/internal/txgate"
)

// gatedAPI makes every external message pass the transaction gate, including
// those sent by tonutils wallets built on top of it.
type gatedAPI struct {
	ton.APIClientWrapped
}

func gateAPI(api ton.APIClientWrapped) ton.APIClientWrapped {
	return gatedAPI{api}
}

func (g gatedAPI) SendExternalMessage(ctx context.Context, msg *tlb.ExternalMessage) error {
	if err := txgate.Check(); err != nil {
		return err
	}
	return g.APIClientWrapped.SendExternalMessage(ctx, msg)
}

func (g gatedAPI) WaitForBlock(seqno uint32) ton.APIClientWrapped {
	return gateAPI(g.APIClientWrapped.WaitForBlock(seqno))
}

func (g gatedAPI) WithRetry(maxRetries ...int) ton.APIClientWrapped {
	return gateAPI(g.APIClientWrapped.WithRetry(maxRetries...))
}

func (g gatedAPI) WithTimeout(timeout time.Duration) ton.APIClientWrapped {
	return gateAPI(g.APIClientWrapped.WithTimeout(timeout))
}
