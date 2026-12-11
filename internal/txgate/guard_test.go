package txgate_test

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	eth    = "github.com/ethereum/go-ethereum/"
	solgo  = "github.com/gagliardetto/solana-go"
	tongo  = "github.com/xssnick/tonutils-go/"
	module = "neuroarb"
)

// manualTools are run by hand and are intentionally not gated.
var manualTools = []string{"cmd/configure_arbitrum_contract/"}

// primitives maps every function that signs, broadcasts or creates an ungated
// client to the files allowed to use it. Each of those files checks the gate.
var primitives = map[string][]string{
	"(*" + eth + "ethclient.Client).SendTransaction":             {"internal/blockchain/evm/client.go"},
	eth + "core/types.SignTx":                                    {"internal/blockchain/evm/wallet.go"},
	eth + "core/types.SignNewTx":                                 nil,
	eth + "core/types.MustSignNewTx":                             nil,
	"(*" + eth + "core/types.Transaction).WithSignature":         nil,
	eth + "crypto.Sign":                                          {"internal/blockchain/evm/wallet.go"},
	eth + "accounts/abi/bind.NewKeyedTransactorWithChainID":      nil,
	eth + "accounts/abi/bind.NewKeyedTransactor":                 nil,
	eth + "accounts/abi/bind.DeployContract":                     nil,
	"(*" + eth + "accounts/abi/bind.BoundContract).Transact":     nil,
	"(*" + eth + "accounts/abi/bind.BoundContract).RawTransact":  nil,
	"(*" + eth + "accounts/abi/bind.BoundContract).Transfer":     nil,
	"(*neuroarb/internal/blockchain/evm.Wallet).PrivateKeyBytes": nil,
	"crypto/ed25519.Sign":                                        {"internal/blockchain/solana/wallet.go", "internal/blockchain/ton/wallet.go"},
	"(crypto/ed25519.PrivateKey).Sign":                           nil,
	"(*" + solgo + ".Transaction).Sign":                          {"internal/blockchain/solana/wallet.go"},
	"(*" + solgo + ".Transaction).PartialSign":                   nil,
	solgo + "/rpc.New":                                           {"internal/blockchain/solana/gated_rpc.go"},
	solgo + "/rpc.NewWithHeaders":                                nil,
	solgo + "/rpc.NewWithCustomRPCClient":                        {"internal/blockchain/solana/gated_rpc.go"},
	tongo + "ton.NewAPIClient":                                   {"internal/blockchain/ton/liteserver_pool.go"},
}

// Raw JSON-RPC submission methods and exchange order endpoints.
var submitLiteral = regexp.MustCompile(`eth_send|sendBundle|sendTransaction|sendBoc|/api/v[0-9]+/order|/v2/blockchain/message`)

// literalSenders build raw submissions; each uses a gated HTTP or RPC client.
var literalSenders = map[string]bool{
	"internal/blockchain/evm/client.go":        true,
	"internal/blockchain/solana/gated_rpc.go":  true,
	"internal/executor/bsc_onchain.go":         true,
	"internal/executor/liquidation_mempool.go": true,
	"internal/executor/mev_zone_client.go":     true,
}

type listed struct {
	ImportPath string
	Dir        string
	Export     string
	GoFiles    []string
	CgoFiles   []string
	Module     *struct{ Path string }
}

func TestNoUngatedSignOrSendSites(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "list", "-deps", "-export", "-json=ImportPath,Dir,Export,GoFiles,CgoFiles,Module", "./...")
	cmd.Dir = root
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}

	exports := map[string]string{}
	var own []listed
	for dec := json.NewDecoder(bytes.NewReader(out)); ; {
		var p listed
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		exports[p.ImportPath] = p.Export
		if p.Module != nil && p.Module.Path == module {
			own = append(own, p)
		}
	}

	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		return os.Open(exports[path])
	})
	relative := func(pos token.Pos) (string, string) {
		p := fset.Position(pos)
		rel, _ := filepath.Rel(root, p.Filename)
		return filepath.ToSlash(rel), p.String()
	}
	manual := func(file string) bool {
		for _, prefix := range manualTools {
			if strings.HasPrefix(file, prefix) {
				return true
			}
		}
		return false
	}

	checked := 0
	for _, p := range own {
		var files []*ast.File
		for _, name := range append(p.GoFiles, p.CgoFiles...) {
			f, err := parser.ParseFile(fset, filepath.Join(p.Dir, name), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
		info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
		conf := types.Config{Importer: imp, FakeImportC: true}
		if _, err := conf.Check(p.ImportPath, fset, files, info); err != nil {
			t.Fatalf("type check %s: %v", p.ImportPath, err)
		}
		checked++

		for ident, obj := range info.Uses {
			fn, ok := obj.(*types.Func)
			if !ok {
				continue
			}
			allowed, guarded := primitives[fn.FullName()]
			if !guarded {
				continue
			}
			file, at := relative(ident.Pos())
			ok = manual(file)
			for _, a := range allowed {
				ok = ok || a == file
			}
			if !ok {
				t.Errorf("%s: %s outside the gated layer", at, fn.FullName())
			}
		}

		for _, f := range files {
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING || !submitLiteral.MatchString(lit.Value) {
					return true
				}
				file, at := relative(lit.Pos())
				if !manual(file) && !literalSenders[file] {
					t.Errorf("%s: raw submission %s outside the gated layer", at, lit.Value)
				}
				return true
			})
		}
	}
	if checked < 20 {
		t.Fatalf("only %d packages checked", checked)
	}
}
