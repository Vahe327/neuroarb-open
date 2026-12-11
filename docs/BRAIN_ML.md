# Python services: `brain_ml` and `contract_executor`

The repository contains two Python packages.

| Package | What it is | Status |
|---|---|---|
| `brain_ml/` | gRPC server with PyTorch models, called by the Go backend | Runs next to the backend. It collects data and trains, but at present none of its output reaches a trading decision (see [Limitations](#limitations)). |
| `contract_executor/` | Alternative Python execution layer for EVM, TON and Solana | Not started by any script or service in the repository, and its entry point cannot execute trades. |

All live trade detection and execution is done by the Go backend and the Rust bots. See [ARCHITECTURE.md](ARCHITECTURE.md).

## brain_ml

### Layout

| Path | Content | Loaded at runtime |
|---|---|---|
| `server.py` | gRPC servicer `BrainMLServicer` and `serve()` entry point | yes |
| `brain_core.py` | `BrainCore`: owns the models, background threads and persistence | yes |
| `config.py` | `BrainConfig` and thread limits | yes |
| `models/` | 14 PyTorch models and `BaseModel` | yes |
| `features/`, `collectors/swap_normalizer.py` | Swap normalization and feature buffers | yes |
| `training/` | `OnlineTrainer`, `BatchTrainer`, `CurriculumSchedule` | yes |
| `cognition/` | Opinion system, hypothesis engine, what-if simulator, meta learner, curiosity engine | yes |
| `analytics/phantom_tracker.py` | Rule-based tracking of "phantom" (not executable) opportunities | yes |
| `ensemble.py` | `BrainEnsembleV2`, a 10-step decision pipeline | constructed, never reached |
| `bootstrap/` | Reads project files at startup into a `WorldModel` | yes |
| `utils/` | Feature encoding and replay buffers | yes |
| `proto/` | `brain.proto` and generated stubs | yes |
| `memory/`, `sandbox/`, `fee_optimizer/`, `execution_learner/`, `collectors/mempool_monitor.py` | 12 modules with consolidation, simulation, fee models, bot analysis and a mempool monitor | no, nothing imports them |

### Running

Dependencies are listed in `brain_ml/requirements.txt` (`torch==2.5.1+cpu` has to be installed from the PyTorch CPU package index). The checked-in stubs require newer `protobuf` and `grpcio` releases than the minimums in that file: `proto/brain_pb2.py` was generated for protobuf 6.31.1 and `proto/brain_pb2_grpc.py` refuses to load with grpcio older than 1.78.0.

```bash
python3 -m venv brain_ml/venv
brain_ml/venv/bin/pip install -r brain_ml/requirements.txt \
    --extra-index-url https://download.pytorch.org/whl/cpu
mkdir -p logs
brain_ml/venv/bin/python brain_ml/server.py   # run from the repository root
```

`serve()` listens on the Unix socket `/tmp/neuroarb_brain.sock` and on TCP port 50051 on all interfaces, without authentication or TLS. Log file (`logs/brain_ml.log`) and data directory (`data/brain_ml`) are relative to the working directory.

### How it is started

- `start.sh` starts `brain_ml/server.py` before the Go backend, using `brain_ml/venv` if present, and waits for the socket.
- If the socket does not exist, the Go backend starts it itself (`startBrainML` in `internal/app/app.go`) with the system `python3` from `PATH`, not the virtual environment.
- `deploy/brain_ml.service` runs `python -m brain_ml.brain_core`. That module has no `__main__` block, so the process exits without starting a server.

### Configuration

All settings are dataclass defaults in `config.py`. `BrainConfig.from_env()` reads these environment variables:

| Variable | Default | Effect |
|---|---|---|
| `BRAIN_ML_SOCKET` | `/tmp/neuroarb_brain.sock` | Unix socket path. The Go client always uses the default. |
| `BRAIN_ML_PORT` | `50051` | TCP port. The Go client always uses `localhost:50051`. |
| `BRAIN_ML_DATA_DIR` | `data/brain_ml` | Data directory |
| `BRAIN_ML_MODELS_DIR` | `data/brain_ml/models` | Model files |
| `BRAIN_ML_THREADS` | `2` | PyTorch threads; also sets `OMP_NUM_THREADS`, `MKL_NUM_THREADS`, `OPENBLAS_NUM_THREADS` |
| `BRAIN_ML_BUFFER` | `50000` | Only changes a value printed in the startup log; buffer sizes use other fields |
| `BRAIN_ML_TRAIN_INTERVAL` | `30` | Seconds between training cycles |
| `PROJECT_ROOT` | parent of `brain_ml/` | Directory scanned by `bootstrap/` |

Several `BrainConfig` fields are not read by any code: the per-model `ModelConfig` entries, `batch_size`, `max_train_time_sec`, `logs_dir`, `max_cpu_percent`, `chain_eval_interval_sec`, the `chain_*` auto-disable settings and the `phantom_min_*` / `phantom_max_spread_variance` thresholds.

### Startup scan

`ProjectScanner` reads `configs/config.yaml`, `configs/limits.yaml`, `configs/tokens/*.json`, the variable names (not values) in `.env`, `go.mod` and the Go sources under `internal/`. The result initializes neutral "opinions" for configured DEXes and tokens. `EndpointTester` then probes the configured RPC URLs if `web3` / `aiohttp` are installed.

`PyYAML`, `web3` and `aiohttp` are not in `requirements.txt`. With a clean install the YAML files are skipped and no endpoints are probed.

### gRPC API and its use by the backend

`proto/brain.proto` defines 23 methods and 50 messages. The Go client is `internal/brain/ml_client.go` (`MLClient`), with stubs in `internal/brain/brainpb/`. It has circuit breaking and health checks, and the backend runs without ML if the server is unavailable.

Methods that are called in a running backend:

| Method | Go call path |
|---|---|
| `FeedSwapData` | `swapBatcher` in `internal/app/app.go`, fed by the scanner swap callback and by Solana Yellowstone account updates, flushed every 200 ms |
| `TrainOnOpportunity` | Detector expiry callback (`connectMLToDetector`); expired opportunities only |
| `TrainOnTradeResult` | Executor trade callback (`connectMLToExecutor`) |
| `GetModelStats`, `GetChainRanking`, `GetRecommendations`, `HealthCheck`, `GetV2Stats` | REST handlers in `internal/api/handlers/brain_ml.go` under `/api/v1/brain/ml/`, and the `brain_ml_stats` WebSocket broadcast |

Methods that have a Go wrapper and call sites in code that is never executed:

| Method | Why the call sites are not reached |
|---|---|
| `EvaluateOpportunity`, `EvaluateOpportunityV2` | See the three cases below |
| `TrainOnSimulation` | `ExecutionLoop` and brain evaluator callback (cases 1 and 2) |
| `CalculateFlashAmount` | `ExecutionLoop` only (case 1) |

1. `ExecutionLoop` (`internal/executor/execution_loop.go`) is constructed in `initCoreServices`, which runs before `initNeuralBrain` creates the ML client. It receives a nil client and there is no setter.
2. `connectBrainToDetector` registers a callback with `Detector.SetBrainEvaluator`; the detector stores it but never calls it.
3. `DecisionEngine.SetMLClient` (`internal/brain/decision.go`) has no caller.

Methods the Go backend never calls: `TrainBatch`, `PredictProfit`, `IsPhantom`, `AssessRisk`, `GetBestTradingWindow`, `GetPhantomList`, `SaveModels`, `LoadModels`, `GetPoolHealth`, `GetFeeOptimization`, `GetCognitionStats`.

### Server behavior worth knowing

- `EvaluateOpportunity` (`BrainCore.evaluate_opportunity`) is the working evaluation path: phantom check first, then a weighted score from profit, risk, phantom, chain quality and timing, plus V2 model outputs for models whose buffers are non-empty. It approves when the score is above 0.5, risk below 0.7 and phantom probability below 0.5.
- `EvaluateOpportunityV2` always fails: `server.py` calls `evaluate_opportunity_v2` with keyword arguments, but the method takes a single `opportunity` dict. The resulting `TypeError` is returned as a normal response with `should_execute=false` and the error text as the reason. `BrainEnsembleV2` is therefore unreachable.
- `CalculateFlashAmount` is mostly rule-based: 2% of pool liquidity, adjusted by spread, risk, gas, competition and pool health, capped at 5% and clamped to the caller's minimum and maximum. Gas cost assumes 300,000 gas and a native token price of 2000 USD; the flash-loan fee is assumed to be zero.
- `GetPoolHealth` and `GetFeeOptimization` return empty values, because `BrainCore` has no `get_pool_health` or `get_fee_optimization` methods.

### Models

Five base models (`BrainCore._models`): `ChainEvaluator`, `PhantomDetector`, `ProfitPredictor`, `RiskAssessor`, `TimingModel`.

Nine additional models (`BrainCore._v2_models`): `SignalFilterModel`, `SlippagePredictorModel`, `PoolHealthModel`, `TimingPredictorModel` (LSTM), `ProfitEstimatorModel`, `GasOptimizerModel`, `RouteEncoderModel`, `BotDetectorModel`, `MevDetectorModel`.

All except the LSTM are small MLPs built on `BaseModel`, trained on CPU from in-memory replay buffers. `RouteEncoderModel` and `MevDetectorModel` are trained but no request handler uses their predictions.

Labels come largely from heuristics rather than from outcomes. For example, `train_on_opportunity` trains the profit model on fixed fractions of the estimated profit and the risk model on spread and liquidity thresholds.

### Background threads

| Thread | Period | Work |
|---|---|---|
| training | 30 s | `train_step` for models with at least 16 samples |
| batch | 10 min | `BatchTrainer.train_batch` over recent swaps |
| cognitive | 10 s | What-if queue, meta learner, hypothesis tests, curiosity tasks |
| autosave | 5 min | Save models |
| gc | 60 s | Garbage collection |

### Persistence

Saved to the models directory: `<name>.pt` for base models, `v2_<name>.pt` for the others, and `opinions.npz`. Replay buffers, per-chain statistics, the phantom tracker, hypotheses and meta-learner checkpoints exist only in memory. Because the additional models are consulted only when their buffer is non-empty, their saved weights are not used after a restart until new samples arrive.

### Protocol files

- `brain_ml/proto/brain.proto` is the source. Python and Go stubs match it.
- `brain_ml/proto/` also holds copies of the Go stubs that are identical to those in `internal/brain/brainpb/`; the backend imports the latter.
- `gen_proto.sh` generates Go code only, not the Python stubs. Its `module=neuroarb` option does not match `go_package` in the `.proto` file, which has no `neuroarb/` prefix.
- `gen_flash.sh` refers to `internal/brain/brainpb/flash_amount.proto`, which does not exist.

## contract_executor

A second, Python implementation of trade execution.

| Path | Content |
|---|---|
| `main.py` | Entry point with its own configuration, risk manager and trade logger |
| `config.py` | A separate `ExecutorConfig` with built-in chain defaults; exported by the package, not used by `main.py` |
| `common/` | Profit calculator, route optimizer, risk manager, retry manager, trade logger; not used by `main.py` |
| `grpc_client/brain_client.py` | Async client for `brain_ml` |
| `evm/` | `EvmFlashExecutor`, route builder, simulator, gas manager, honeypot checker, balance tracker, ABIs |
| `ton/` | Swap and multi-hop executors, message builder, jetton manager, forward-fee optimizer |
| `solana/` | `SolanaFlashExecutor` (MarginFi flash loan, Jupiter swaps, Jito bundles, snapshot/verify instructions) |

### What `main.py` does when run

1. Loads a YAML file from `EXECUTOR_CONFIG`, by default `contract_executor/configs/config.yaml`. No such file is in the repository, so defaults with no chains are used.
2. Connects to `brain_ml`.
3. Tries to build executors for configured chains.
4. Runs a trade loop that only sleeps and reconnects, and a "honeypot scanner" loop that only requests model statistics.

`execute_opportunity()` in `main.py` is never called. It also could not work:

- `_build_executors` passes `chain_config=` and `brain_client=` arguments, while the classes expect `(chain_config, contract_address, private_key)` (EVM) or `(config)` (TON, Solana). Every construction fails and is logged.
- It calls `executor.execute(...)`; the classes provide `execute_opportunity`, `execute_swap` or `execute_triangle` instead.
- Its brain client uses `EvaluateOpportunityV2`, which always fails on the server (see above).

The EVM modules use `evm/abi/SafeFlashArbitrage.json` and `evm/abi/HoneypotScanner.json`. The source of `SafeFlashArbitrage` is `Contrackt/evm/contracts/SafeFlashArbitrage_FreeOnly.sol`; the repository has no Solidity source for `HoneypotScanner`. The TON opcodes for `execute_swap` and `start_route` match `Contrackt/ton/`, and the Solana instruction names match `Contrackt/solana/flash_arb.rs`; nothing here was tested against a network.

Every signing and sending call checks the [transaction gate](GO_BACKEND.md#transaction-gate) file (`txgate.py`), so nothing is sent unless the Go backend publishes it as open. `EXECUTOR_DRY_RUN` is read by `config.py`, which `main.py` does not use.

There is no requirements file for this package. Its imports include `grpcio`, `protobuf`, `pyyaml`, `web3`, `eth-account`, `aiohttp`, `solana`, `solders`, `spl`, `pytoniq`, `pytoniq-core` and `tonsdk`.

### Environment variables

Read by `main.py`: `EXECUTOR_CONFIG`.

Read by `config.py` (`ExecutorConfig.load`):

| Variable | Meaning |
|---|---|
| `BRAIN_GRPC_ADDRESS`, `BRAIN_GRPC_TIMEOUT_SEC` | Brain server address and timeout |
| `EXECUTOR_DRY_RUN` | `1`, `true` or `yes` enables dry run |
| `EXECUTOR_TRADE_LOG_DIR` | Trade log directory (default `logs/trades`) |
| `EXECUTOR_MAX_SLIPPAGE_BPS`, `EXECUTOR_MIN_PROFIT_USD`, `EXECUTOR_MAX_GAS_USD`, `EXECUTOR_MAX_TRADE_USD`, `EXECUTOR_MAX_DAILY_GAS_USD` | Limits |
| `EXECUTOR_ALLOWED_CHAINS`, `EXECUTOR_ALLOWED_DEXES` | Comma-separated allow lists |
| `EXECUTOR_<CHAIN>_RPC_HTTP`, `EXECUTOR_<CHAIN>_RPC_WSS` | Per-chain RPC override |
| `EXECUTOR_<CHAIN>_FLASH_ARB_ADDRESS`, `EXECUTOR_<CHAIN>_HONEYPOT_SCANNER_ADDRESS` | Contract addresses, applied to chains loaded from YAML |
| `ARBITRUM_RPC_HTTP`, `ARBITRUM_RPC_WSS`, `BSC_RPC_HTTP`, `BSC_RPC_WSS`, `BASE_RPC_HTTP`, `BASE_RPC_WSS`, `POLYGON_RPC_HTTP`, `POLYGON_RPC_WSS`, `SOLANA_RPC_HTTP`, `SOLANA_RPC_WSS`, `TON_RPC_HTTP` | RPC endpoints for the built-in defaults |

## Limitations

Effect on trading:

- No ML result currently influences a trade. All evaluation and sizing calls are in unreached code paths (listed above). Even in `ExecutionLoop`, an ML veto is only logged and execution proceeds.
- Opportunity training happens only on expiry, and simulation training never happens.

Data quality:

- The scanner callback sends raw on-chain reserve integers (not scaled by token decimals). `normalize_from_dict` treats them as USD when deriving pool reserves, so liquidity features learned from live swaps are not in USD.
- The detector's gas price is in wei, but `connectMLToDetector` sends it in the `gas_price_gwei` field without conversion.
- `connectMLToExecutor` sends the trade's gas cost in the `gas_used` field, and the same value is treated as gas units by the server.

Defects inside the Python service (most are hidden by broad exception handlers):

- `feed_swap_data` calls `TemporalFeatureBuffer.add` with one argument instead of two and calls a missing `get_recent_sequence`, so the temporal buffer stays empty and the 10-minute LSTM training from it never runs.
- The meta learner's adaptive learning rates look for a `_optimizer` attribute, which only the LSTM model has; `BaseModel` uses `optimizer`.
- A curiosity "anomaly" task compares the tuple returned by `predict_health` with a number.
- `OnlineTrainer` is constructed but never called; `CurriculumSchedule` is only reported in statistics.

Operations and security:

- The gRPC server accepts unauthenticated connections on all network interfaces, including `SaveModels`, `LoadModels` and all training methods. Restrict the port with a firewall.
- Model files are loaded with `torch.load(..., weights_only=False)`, so only trusted files may be placed in the models directory.
- The systemd unit for `brain_ml` does not start a server.
- The only Python test is `contract_executor/tests/test_txgate.py`.
