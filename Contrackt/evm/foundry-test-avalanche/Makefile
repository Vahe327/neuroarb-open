FORK_URL = http://localhost:9650/ext/bc/C/rpc

test-avax:
	forge test --fork-url $(FORK_URL) -vvvv

test-quick:
	forge test --fork-url $(FORK_URL) -v

test-survey:
	forge test --fork-url $(FORK_URL) --match-test "test_survey|test_borrower_token" -vv

test-infra:
	forge test --fork-url $(FORK_URL) --match-test "test_dex|test_oracle|test_bot_state|test_aave_flash" -vv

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

.PHONY: test-avax test-quick test-survey test-infra test-b1 test-b2 test-b3 test-b4 test-b5 test-reverts test-gas test-liquidations
