FORK_URL = http://127.0.0.1:18545

test-sonic:
	forge test --fork-url $(FORK_URL) -vvvv

test-quick:
	forge test --fork-url $(FORK_URL) -v

test-survey:
	forge test --fork-url $(FORK_URL) --match-test "test_survey|test_borrower_token" -vv

test-infra:
	forge test --fork-url $(FORK_URL) --match-test "test_beets|test_spooky|test_shadow|test_oracle|test_bot_state" -vv

test-b1:
	forge test --fork-url $(FORK_URL) --match-test "test_liquidate_borrower1" -vvvv

test-b2:
	forge test --fork-url $(FORK_URL) --match-test "test_liquidate_borrower2" -vvvv

test-b3:
	forge test --fork-url $(FORK_URL) --match-test "test_liquidate_borrower3" -vvvv

test-b4:
	forge test --fork-url $(FORK_URL) --match-test "test_liquidate_borrower4" -vvvv

test-b5:
	forge test --fork-url $(FORK_URL) --match-test "test_liquidate_borrower5" -vvvv

test-reverts:
	forge test --fork-url $(FORK_URL) --match-test "test_revert" -vvvv

test-gas:
	forge test --fork-url $(FORK_URL) --gas-report

test-liquidations:
	forge test --fork-url $(FORK_URL) --match-test "test_liquidate" -vvvv

# BSC Arbitrage Fork Tests
test-bsc:
	forge test --fork-url https://bsc-dataseed1.binance.org --match-contract BSCArbitrage -vvv

# Avalanche Liquidation Fork Tests
test-avax:
	forge test --fork-url https://api.avax.network/ext/bc/C/rpc --match-contract AvalancheLiquidation -vvv

# All fork tests
test-all-forks: test-sonic test-bsc test-avax

.PHONY: test-sonic test-quick test-survey test-infra test-b1 test-b2 test-b3 test-b4 test-b5 test-reverts test-gas test-liquidations test-bsc test-avax test-all-forks
