# Web client (`neuroarb-client/`)

A single-page dashboard for the Go backend, plus one page that talks directly to the Rust Sonic bot.

Stack (from `package.json`): React 18, TypeScript, Vite 5, React Router 6, TanStack Query 5, Zustand 4, Tailwind CSS 3, i18next, Recharts, `decimal.js`, `viem`.

## Build and run

```bash
cd neuroarb-client
cp .env.example .env      # optional, the defaults match a local backend
npm install
npm run dev               # Vite dev server on port 3000
```

| Script | Command |
|---|---|
| `npm run dev` | `vite` |
| `npm run build` | `tsc && vite build`, output in `dist/` |
| `npm run preview` | `vite preview` |
| `npm run lint` | ESLint, zero warnings allowed |
| `npm run type-check` | `tsc --noEmit` |

`vite.config.ts` sets the `@` alias to `src/`, listens on all interfaces, emits source maps only in development mode, and strips `console` and `debugger` in production builds. It defines no development proxy: in development the client calls the backend by absolute URL, and port 3000 is one of the origins the Go server allows by default.

### Environment variables

Read in `src/config/index.ts` and `src/components/auth/ProtectedRoute.tsx`.

| Variable | Default | Notes |
|---|---|---|
| `VITE_API_URL` | `http://localhost:8080/api/v1` in development, `/api/v1` in production | In a production build a value containing `localhost` is ignored. |
| `VITE_WS_URL` | `ws://localhost:8080/api/v1/ws`; in production `ws(s)://<page host>/api/v1/ws` | Same `localhost` rule. |
| `VITE_SONIC_WS_URL` | `ws://localhost:8082/ws`; in production `ws(s)://<page host>/api/sonic/ws` | Same `localhost` rule. Not listed in `.env.example`. |
| `VITE_APP_NAME` | `NeuroArb` | |
| `VITE_VERSION` | `1.0.0` | |
| `VITE_SKIP_AUTH` | unset | `true` disables the route guard, in development builds only. |

A production deployment needs a reverse proxy that serves `dist/`, forwards `/api/v1` (including the WebSocket) to the Go server, and forwards `/api/sonic/` to the Sonic bot with that prefix removed. The repository does not contain such a proxy configuration. If the page origin differs from the backend's defaults, add it to the backend's allowed origins (see [CONFIGURATION.md](CONFIGURATION.md)), otherwise the WebSocket upgrade is rejected.

### External services called from the browser

- Public JSON-RPC endpoints for BSC, Avalanche and Sonic (`src/lib/rpc/balances.ts`).
- CoinGecko simple price API, for native token prices.
- TrustWallet and Solana token-list repositories, as token logo fallbacks (`src/config/tokens.ts`).
- Google Fonts (`index.html`).

## Pages

Routes are declared in `src/routes/index.tsx`. All pages except login and password recovery sit behind `ProtectedRoute`. `/dashboard` redirects to `/`, and `/register` redirects to `/login`.

| Route | Page | Data source | In sidebar |
|---|---|---|---|
| `/login` | `LoginPage` | `POST /auth/login` | - |
| `/forgot-password` | `ForgotPasswordPage` | `POST /auth/forgot-password` | - |
| `/` | `DashboardPage` | trade stats, P&L, balances, opportunities, brain status, `/status` | yes |
| `/balances` | `BalancesPage` | `/wallets`, then public RPC | yes |
| `/balances/:chain` | `ChainBalancePage` | `/balances/:chain` | - |
| `/wallets` | `WalletsPage` | `/wallets`, `/wallets/withdrawals`; deposit and withdraw tabs are disabled placeholders | yes |
| `/trades`, `/trades/:id` | `TradesPage`, `TradeDetailsPage` | `/trades`, `/trades/:id`, live `trade_update` | yes |
| `/executions` | `ExecutionsPage` | `/trades`, live `trade_update`, `execution_loop_stats` | no |
| `/opportunities`, `/opportunities/:id` | `OpportunitiesPage`, `OpportunityDetailsPage` | `/opportunities`, `/scanner/status`, WebSocket | yes |
| `/prices` | `PricesPage` | `/prices` | no |
| `/analytics` | `AnalyticsPage` | `/analytics/pnl`, `/analytics/chains`, `/analytics/summary` | yes |
| `/brain` | `BrainPage` | `/brain/*`, `/settings/trading` (trading mode switch), WebSocket | yes |
| `/monitor` | `MonitorPage` | WebSocket `execution_monitor`, `onchain_eval` | yes |
| `/liquidations` | `LiquidationsPage` | WebSocket `liquidation_*` | yes |
| `/sonic` | `SonicPage` | Sonic bot WebSocket and HTTP | yes |
| `/contracts` | `ContractsPage` | `/contracts`, then public RPC for balances | yes |
| `/logs` | `LogsPage` | WebSocket log stream | yes |
| `/settings` | `SettingsPage` | `/settings` | yes |

The only trading control exposed in the interface is the mode switch (`auto`, `alert`, `dry_run`) on the Brain page. The mode drives the [transaction gate](GO_BACKEND.md#transaction-gate) and is owner only.

The interface is translated with i18next into English and Russian, 17 namespaces per language under `src/lib/i18n/locales/`.

## State

Server data is fetched through TanStack Query (`src/lib/hooks/`). Live data is kept in Zustand stores (`src/store/`).

| Store | Contents | Persisted in `localStorage` |
|---|---|---|
| `authStore` | user, access token (memory only), refresh token | user and login flag |
| `appStore` | sidebar, language, system status, scanner status, WebSocket flag | sidebar and language |
| `opportunityStore` | up to 100 deduplicated opportunities, sorted by net profit | yes |
| `tradeStore` | last 100 live trades, execution loop stats | yes |
| `balanceStore` | balances per chain | yes |
| `brainStore` | brain and ML statistics | yes |
| `monitorStore` | latest execution monitor snapshot, timing history | yes |
| `liquidationStore` | stats and recent liquidation events | yes (borrower snapshot excluded) |
| `priceStore` | live prices, 30 s maximum age | no |
| `onchainEvalStore` | on-chain evaluation history per route | no |
| `sonicStore` | everything on the Sonic page | no |
| `logStore` | up to 1000 log entries | no |
| `notificationStore` | header notifications | no |
| `settingsStore` | unsaved settings form | no |

## Authentication

`apiClient` (`src/lib/api/client.ts`) adds `Authorization: Bearer <token>`, applies a 15 s timeout, accepts both the `{success, data}` envelope and bare JSON, and raises an `auth:unauthorized` event on a 401. `authStore.refreshAccessToken` calls `POST /auth/refresh` with the stored refresh token. The main WebSocket client sends `{"type":"auth","data":{"token":...}}` as its first message; the token is never placed in the URL.

## HTTP API usage

Paths are relative to `/api/v1`. "Used" means a mounted page or component calls it.

| Method and path | Client function | Used |
|---|---|---|
| `POST /auth/login`, `/auth/logout`, `GET /auth/me` | `authApi` | yes |
| `POST /auth/forgot-password` | `authApi.forgotPassword` | yes |
| `POST /auth/refresh` | `authStore.refreshAccessToken` | only if a refresh token exists |
| `POST /auth/register`, `/auth/reset-password` | `authApi` | no (no route renders them) |
| `GET /status` | `controlApi.getStatus` | yes |
| `POST /control/pause`, `/resume`, `/emergency-stop`, `/rebalance`, `/restart` | `controlApi` | no (`BotControl` is not rendered) |
| `GET /wallets` | `walletsApi.getAll` | yes |
| `GET /wallets/withdrawals` | `walletsApi.getWithdrawals` | yes |
| `GET /wallets/:chain`, `/wallets/:chain/deposit`; `POST /wallets/create`, `/import`, `/withdraw` | `walletsApi` | no |
| `GET /balances/:chain` | `balancesApi.getByChain` | yes |
| `GET /balances`, `/balances/history` | `balancesApi` | no |
| `GET /trades`, `/trades/:id`, `/trades/recent`, `/trades/stats` | `tradesApi` | yes |
| `GET /opportunities`, `/opportunities/:id` | `opportunitiesApi` | yes |
| `GET /opportunities/history` | `opportunitiesApi.getHistory` | no |
| `GET /prices` | `pricesApi` | yes |
| `GET /scanner/status` | `scannerApi` | yes |
| `GET /settings`, `PUT /settings` | `settingsApi` | yes |
| `PUT /settings/trading` | `settingsApi.updateTrading` | yes (Brain page) |
| `PUT /settings/risk`, `/security`, `/ai`, `/notifications`; `/tokens/whitelist`, `/tokens/blacklist` | `settingsApi` | no |
| `GET /analytics/pnl`, `/chains`, `/summary` | `analyticsApi` | yes |
| `GET /analytics/daily`, `/tokens` | `analyticsApi` | no |
| `GET /brain/stats`, `/brain/decisions`, `/brain/ml/stats`, `/ml/chains`, `/ml/recommendations` | `brainApi` | yes |
| `GET /brain/nodes`, `/hypotheses`, `/predictions`, `/shards`, `/brain/ml/health` | `brainApi` | no |
| `GET /contracts` | `contractsApi` | yes |
| `GET /tokens/icon/:chain/:address` | image URL built in `src/config/tokens.ts` | yes |

Backend routes with no client caller at all include `/config`, `/stats`, `/security/check`, `/risk/*`, `/trading/*`, `/balances/refresh`, `/control/status`, `/brain/status` and `/benchmark`.

## Main WebSocket

Endpoint `/api/v1/ws`, client `src/lib/websocket/client.ts`, subscriptions in `useWebSocket` and `useLogs`. The client pings every 15 s, reconnects with exponential backoff up to 30 s, and reconnects after 60 s of silence.

Client to server: `auth`, `ping`, `subscribe_logs` (`{level}`), `unsubscribe_logs`.

| Server message | Handled by client | Notes |
|---|---|---|
| `subscribed`, `pong` | yes | |
| `system_status` | yes | sent on authentication and on request |
| `opportunity` | yes | from the Go detector and the Avalanche bot; Sonic bot opportunities lack `dexes` and are dropped here |
| `trade_update` | yes | from the Go executor and forwarded from the Rust bots, in different shapes |
| `execution_loop_stats`, `execution_monitor` | yes | |
| `onchain_eval` | yes | |
| `scanner_status`, `brain_status`, `brain_ml_stats`, `alert` | yes | |
| `balance_update` | yes | see Limitations |
| `liquidation_stats`, `_borrowers`, `_detected`, `_opportunity`, `_result`, `_withdrawal` | yes | |
| `logs_subscribed`, `log_entry`, `log_entry_batch` | yes | only while the Logs page is open |
| `liquidation_latency`, `liquidation_latency_stats` | no | sent by the backend, ignored |
| `chain_event` | no | forwarded from the Sonic bot, ignored here |
| `opportunities`, `error` | no | |
| `price_update` | subscribed | never sent; price broadcasting is disabled in `forwardEvents` |

## Sonic bot connection

`useSonicWebSocket` is active only on `/sonic`. It uses a separate client (`src/lib/websocket/sonicClient.ts`) without authentication, and two HTTP calls derived from the WebSocket URL: `GET /api/trades?limit=100` and `GET /api/stats`. Messages consumed: `subscribed`, `pong`, `execution_monitor` (including the `wallet` block), `opportunity`, `onchain_eval`, `trade_update`, `chain_event`. These match what `neuroarb-sonic/src/api/mod.rs` sends. The Go server also proxies the same bot, but its proxy drops the `wallet` block when merging monitor data.

## Limitations

### Authentication

- `POST /auth/login` and `/auth/register` create a refresh session but `models.AuthResponse` returns only `token` and `user`. The client therefore never receives a refresh token. After a page reload the persisted login flag still says "authenticated" while the in-memory access token is gone: protected pages open, but data requests fail and the WebSocket does not connect until the user logs out and in again.
- Password recovery does not work end to end: the backend creates a reset token but sends no e-mail, and the client has no reset page.
- The wallet and settings-saving requests are owner only; for another account they fail with 403 and the client has no specific message for it.

### Request and response mismatches

- `GET /status` returns the status object itself; `controlApi.getStatus` expects `{status: ...}`. Every poll overwrites the stored status with `undefined`.
- The same object differs from the client's `SystemStatus` type: chains carry `enabled` and `healthy` (the widget reads `connected`), and `uptime` is in nanoseconds (the formatter expects seconds). The dashboard status bar is not reliable.
- `GET /opportunities/:id` returns the opportunity directly, with snake_case fields; the client expects `{opportunity: ...}`. The details page always shows "not found".
- `GET /brain/decisions` returns `decisions_today`, `profitable_today`, `losses_today`, `success_rate`; the Brain page reads `totalDecisions`, `executeDecisions`, `skipDecisions`, `avgConfidence` and shows zeros.
- `GET /prices?chain=X` returns a `pair -> dex` map without the chain level, which `transformPrices` does not expect. Filtering the Prices page by chain does not work.
- `GET /brain/nodes` returns topology statistics rather than nodes (unused by the client).
- `POST /control/pause` and similar return `{status: "paused", ...}` while the unused client hooks expect a full status object. `POST /wallets/withdraw` returns `{withdrawal: ...}` while the client type is flat.
- Withdrawal records use the status `completed`; the history badge treats only `success` as successful.

### Live events

- The client treats only the status `success` as a successful trade. The Go executor and both Rust bots report `confirmed` (and `submitted` or `sent`), so successful trades raise a "Trade Failed" notification.
- Go `trade_update` messages have no `tokens`, `dexes`, `type` or `timestamp`, and `executionTimeMs` carries nanoseconds. Because the payload already looks camelCase, it is stored without normalisation. `ExecutionsPage` reads `trade.tokens.length` without a guard and can crash on such an entry.
- Avalanche bot `opportunity` messages have no `spreadPercent`, `liquidityUsd` or `expiresAt`, and `path` is a string instead of a list of legs. Opening such an entry's detail dialog on `OpportunitiesPage` fails on `path.map`, and the entries never expire from the store.
- `balance_update` is built by asserting the state data to a map, while the state manager publishes a struct pointer, so balance and USD value arrive empty.
- `alert` messages carry risk levels (`low`, `medium`, `high`, `critical`) where the client expects `info`, `warning`, `error`.
- On the Sonic page, evaluation statuses sent by the bot (`sim_pass`, `sim_fail`, `tx_sent`) do not match the styled values (`found`, `simulated`, `executed`, `rejected`, `reverted`) and all fall back to the "rejected" style. The bot's per-block summary, also sent as `onchain_eval`, has no route and is ignored.
- Historical Sonic trades from `/api/trades` have no profit field, and their gas cost (denominated in the native token) is placed in the USD gas field.

### Settings page

- The form draft is initialised from hard-coded defaults on first render, before the server settings arrive, and is not replaced afterwards. After a save it is reset to the values from before the save.
- `PUT /settings` replaces whole sections. The tabs send partial sections, so omitted fields are stored as zero (`maxGasCostUsd`, `maxPriceImpactPct`, `maxTradesPerDay`, `minConfidence`, `maxRiskScore`). Saving the Trading tab sends empty `baseAssets`, which clears the enabled chain list; minimum profit and liquidity start from fixed values rather than stored ones.
- The page can set only `auto` or `alert`, overwriting `dry_run`. The mode it sends takes effect at once, and because of the draft defaults above, saving a tab can switch trading to `alert`, which survives a restart. `PUT /settings` does not pass the maximum trade size to the detector.
- The Security tab is a static mock-up: the two-factor badge, the API key and the "create key" button are not connected to anything. There is no two-factor authentication or API key management in the backend routes.

### Other

- The analytics P&L endpoint computes equity from a fixed starting value of 10,000 USD, and the dashboard chart plots that equity.
- Without ClickHouse the trade endpoints and `/analytics/tokens` and `/analytics/chains` return server errors.
- Not mounted anywhere: `BotControl`, `MobileNav`, `Footer`, `TradingViewChart`, `RegisterPage`. Several hooks in `src/lib/hooks/` have no caller.
- `VITE_ENABLE_DEVTOOLS` is declared in `vite-env.d.ts` but never read.
- The client has no automated tests.
