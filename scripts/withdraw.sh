#!/bin/bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PROJECT_DIR="$(dirname "$SCRIPT_DIR")"

# Load .env
if [ -f "$PROJECT_DIR/.env" ]; then
    set -a
    source "$PROJECT_DIR/.env"
    set +a
fi

#  COLORS

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
CYAN='\033[0;36m'
MAGENTA='\033[0;35m'
WHITE='\033[1;37m'
DIM='\033[2m'
BOLD='\033[1m'
NC='\033[0m' # No Color

#  CONTRACT REGISTRY

# Arbitrage bots
declare -A ARB_CONTRACTS=(
    ["bsc"]="${BSC_FLASH_BOT_ADDRESS:-}"
    ["avalanche"]="${AVALANCHE_FLASH_BOT_ADDRESS:-}"
    ["sonic"]="${SONIC_FLASH_BOT_ADDRESS:-}"
    ["arbitrum"]="${ARBITRUM_FLASH_BOT_ADDRESS:-}"
)

# Liquidation bots
declare -A LIQ_CONTRACTS=(
    ["bsc"]="${BSC_LIQUIDATION_BOT_ADDRESS:-}"
    ["avalanche"]="${AVALANCHE_LIQUIDATION_BOT_ADDRESS:-}"
    ["sonic"]="${SONIC_LIQUIDATION_BOT_ADDRESS:-}"
)

# RPC endpoints
declare -A RPC_URLS=(
    ["bsc"]="http://127.0.0.1:8545"
    ["avalanche"]="http://localhost:9650/ext/bc/C/rpc"
    ["sonic"]="http://127.0.0.1:18545"
    ["arbitrum"]="https://arbitrum-one-rpc.publicnode.com"
)

# Chain IDs
declare -A CHAIN_IDS=(
    ["bsc"]="56"
    ["avalanche"]="43114"
    ["sonic"]="146"
    ["arbitrum"]="42161"
)

# Native currency names
declare -A NATIVE_NAMES=(
    ["bsc"]="BNB"
    ["avalanche"]="AVAX"
    ["sonic"]="S"
    ["arbitrum"]="ETH"
)

# Chain display colors
declare -A CHAIN_COLORS=(
    ["bsc"]="$YELLOW"
    ["avalanche"]="$RED"
    ["sonic"]="$BLUE"
    ["arbitrum"]="$CYAN"
)

#  KNOWN TOKENS PER CHAIN

declare -A BSC_TOKENS=(
    ["WBNB"]="0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c"
    ["USDT"]="0x55d398326f99059fF775485246999027B3197955"
    ["USDC"]="0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d"
    ["BUSD"]="0xe9e7CEA3DedcA5984780Bafc599bD69ADd087D56"
    ["BTCB"]="0x7130d2A12B9BCbFAe4f2634d864A1Ee1Ce3Ead9c"
    ["ETH"]="0x2170Ed0880ac9A755fd29B2688956BD959F933F8"
    ["CAKE"]="0x0E09FaBB73Bd3Ade0a17ECC321fD13a19e81cE82"
)

declare -A AVAX_TOKENS=(
    ["WAVAX"]="0xB31f66AA3C1e785363F0875A1B74E27b85FD66c7"
    ["USDT"]="0x9702230A8Ea53601f5cD2dc00fDBc13d4dF4A8c7"
    ["USDTe"]="0xc7198437980c041c805A1EDcbA50c1Ce5db95118"
    ["USDC"]="0xB97EF9Ef8734C71904D8002F8b6Bc66Dd9c48a6E"
    ["USDCe"]="0xA7D7079b0FEaD91F3e65f86E8915Cb59c1a4C664"
    ["WETHe"]="0x49D5c2BdFfac6CE2BFdB6640F4F80f226bc10bAB"
    ["BTCb"]="0x152b9d0FdC40C096DE20232Db4820c70066f5E4F"
    ["WBTCe"]="0x50b7545627a5162F82A992c33b87aDc75187B218"
)

declare -A SONIC_TOKENS=(
    ["wS"]="0x039e2fB66102314Ce7b64Ce5Ce3E5183bc94aD38"
    ["USDC"]="0x29219dd400f2Bf60E5a23d13Be72B486D4038894"
    ["scUSD"]="0xd3DCe716f3eF535C5Ff8d041c1Aa4C015142959a"
    ["WETH"]="0x50c42dEAcD8Fc9773493ED674b675bE577f2634b"
    ["stS"]="0xE5DA20F15420aD15DE0fa650600aFc998bbE3955"
)

declare -A ARB_TOKENS=(
    ["WETH"]="0x82aF49447D8a07e3bd95BD0d56f35241523fBab1"
    ["USDT"]="0xFd086bC7CD5C481DCC9C85ebE478A1C0b69FCbb9"
    ["USDC"]="0xaf88d065e77c8cC2239327C5EDb3A432268e5831"
    ["USDCe"]="0xFF970A61A04b1cA14834A43f5dE4533eBDDB5CC8"
    ["WBTC"]="0x2f2a2543B76A4166549F7aaB2e75Bef0aefC5B0f"
    ["ARB"]="0x912CE59144191C1204E64559FE8253a0e49E6548"
)

#  FUNCTION SIGNATURES

BALANCE_OF_SIG="0x70a08231"
WITHDRAW_SIG="0xf3fef3a3"       # withdraw(address,uint256)
WITHDRAW_ALL_SIG="0xfa09e630"   # withdrawAll(address)
WITHDRAW_NATIVE_SIG="0xd3b5be1a" # withdrawBNB()
WITHDRAW_ETH_SIG="0x205c2878"    # withdrawETH()

#  PRIVATE KEY

PRIVATE_KEY="${BSC_WALLET_PRIVATE_KEY:-${SONIC_WALLET_PRIVATE_KEY:-${AVALANCHE_WALLET_PRIVATE_KEY:-}}}"

if [ -z "$PRIVATE_KEY" ]; then
    echo -e "${RED}ERROR: Private key not found in .env${NC}"
    exit 1
fi

OWNER="${BOT_WALLET_ADDRESS:?set BOT_WALLET_ADDRESS}"

#  HELPERS

pad_address() {
    local addr="${1#0x}"
    printf "0x%064s" "$addr" | tr ' ' '0'
}

hex_to_ether() {
    local hex="${1#0x}"
    hex="${hex#"${hex%%[!0]*}"}"
    [ -z "$hex" ] && { echo "0"; return; }
    python3 -c "
w=int('$hex',16)
if w==0: print('0')
else:
    a=w/10**18
    print(f'{a:.6f}' if a>=0.01 else (f'{a:.18f}'.rstrip('0') if a>0 else '0'))
"
}

hex_to_token_amount() {
    local hex="${1#0x}"
    local decimals="${2:-18}"
    hex="${hex#"${hex%%[!0]*}"}"
    [ -z "$hex" ] && { echo "0"; return; }
    python3 -c "
w=int('$hex',16)
if w==0: print('0')
else:
    a=w/10**$decimals
    print(f'{a:.6f}' if a>=0.01 else (f'{a:.18f}'.rstrip('0') if a>0 else '0'))
"
}

eth_call() {
    local rpc="$1" to="$2" data="$3"
    local result
    result=$(curl -s --max-time 5 -X POST "$rpc" \
        -H "Content-Type: application/json" \
        -d "{\"jsonrpc\":\"2.0\",\"method\":\"eth_call\",\"params\":[{\"to\":\"$to\",\"data\":\"$data\"},\"latest\"],\"id\":1}" \
        2>/dev/null)
    echo "$result" | python3 -c "import sys,json; d=json.load(sys.stdin); print(d.get('result','0x0'))" 2>/dev/null || echo "0x0"
}

get_native_balance() {
    local rpc="$1" addr="$2"
    local result
    result=$(curl -s --max-time 5 -X POST "$rpc" \
        -H "Content-Type: application/json" \
        -d "{\"jsonrpc\":\"2.0\",\"method\":\"eth_getBalance\",\"params\":[\"$addr\",\"latest\"],\"id\":1}" \
        2>/dev/null)
    echo "$result" | python3 -c "import sys,json; d=json.load(sys.stdin); print(d.get('result','0x0'))" 2>/dev/null || echo "0x0"
}

get_token_balance() {
    local rpc="$1" token="$2" holder="$3"
    local padded
    padded=$(pad_address "$holder")
    padded="${padded#0x}"
    eth_call "$rpc" "$token" "${BALANCE_OF_SIG}${padded}"
}

declare -A TOKEN_DECIMALS_CACHE
get_token_decimals() {
    local rpc="$1" token="$2"
    local key="${rpc}:${token}"
    if [ -n "${TOKEN_DECIMALS_CACHE[$key]+x}" ]; then
        echo "${TOKEN_DECIMALS_CACHE[$key]}"; return
    fi
    local result
    result=$(eth_call "$rpc" "$token" "0x313ce567")
    local dec
    dec=$(python3 -c "print(int('${result#0x}' or '0', 16))" 2>/dev/null || echo "18")
    (( dec == 0 || dec > 77 )) && dec=18
    TOKEN_DECIMALS_CACHE[$key]="$dec"
    echo "$dec"
}

get_tokens_for_chain() {
    local chain="$1"
    case "$chain" in
        bsc)       for k in "${!BSC_TOKENS[@]}";   do echo "$k:${BSC_TOKENS[$k]}";   done ;;
        avalanche) for k in "${!AVAX_TOKENS[@]}";   do echo "$k:${AVAX_TOKENS[$k]}";  done ;;
        sonic)     for k in "${!SONIC_TOKENS[@]}";   do echo "$k:${SONIC_TOKENS[$k]}"; done ;;
        arbitrum)  for k in "${!ARB_TOKENS[@]}";     do echo "$k:${ARB_TOKENS[$k]}";   done ;;
    esac
}

send_tx() {
    local rpc="$1" chain_id="$2" to="$3" data="$4" desc="$5"

    echo -e "    ${DIM}TX: $desc${NC}"

    if command -v cast &>/dev/null; then
        local output
        output=$(cast send --rpc-url "$rpc" \
            --private-key "0x$PRIVATE_KEY" \
            --chain "$chain_id" \
            "$to" "$data" 2>&1) || true

        if echo "$output" | grep -q "transactionHash"; then
            local hash
            hash=$(echo "$output" | grep "transactionHash" | awk '{print $2}')
            echo -e "    ${GREEN}OK: $hash${NC}"
            return 0
        else
            echo -e "    ${RED}FAIL: $output${NC}"
            return 1
        fi
    else
        python3 << PYEOF
import json, sys
try:
    from web3 import Web3
except ImportError:
    print("    ERROR: pip install web3 / install foundry (cast)")
    sys.exit(1)

w3 = Web3(Web3.HTTPProvider("$rpc"))
if not w3.is_connected():
    print("    ERROR: Cannot connect to $rpc")
    sys.exit(1)

account = w3.eth.account.from_key("0x$PRIVATE_KEY")
nonce = w3.eth.get_transaction_count(account.address)

try:
    gas_price = w3.eth.gas_price
except:
    gas_price = w3.to_wei(5, 'gwei')

tx = {
    'to': Web3.to_checksum_address("$to"),
    'data': "$data",
    'nonce': nonce,
    'gas': 200000,
    'gasPrice': gas_price,
    'chainId': $chain_id,
}

try:
    tx['gas'] = int(w3.eth.estimate_gas(tx) * 1.2)
except Exception as e:
    print(f"    ERROR gas estimate: {e}")
    sys.exit(1)

signed = account.sign_transaction(tx)
tx_hash = w3.eth.send_raw_transaction(signed.raw_transaction)
print(f"    \033[0;32mOK: {tx_hash.hex()}\033[0m")

receipt = w3.eth.wait_for_transaction_receipt(tx_hash, timeout=60)
if receipt.status == 1:
    print(f"    \033[0;32mCONFIRMED (block {receipt.blockNumber}, gas {receipt.gasUsed})\033[0m")
else:
    print(f"    \033[0;31mREVERTED!\033[0m")
    sys.exit(1)
PYEOF
    fi
}

#  UI HELPERS

clear_screen() {
    printf '\033[2J\033[H'
}

print_header() {
    echo -e "${BOLD}${CYAN}"
    echo "  ╔══════════════════════════════════════════════════════╗"
    echo "  ║         NEUROARB — Withdrawal Terminal              ║"
    echo "  ╚══════════════════════════════════════════════════════╝"
    echo -e "${NC}"
    echo -e "  ${DIM}Owner: $OWNER${NC}"
    echo ""
}

print_separator() {
    echo -e "  ${DIM}──────────────────────────────────────────────────────${NC}"
}

# Read single key press
read_choice() {
    local prompt="$1"
    local var_name="$2"
    echo -ne "  ${BOLD}${prompt}${NC} "
    read -r choice
    eval "$var_name=\"\$choice\""
}

#  BALANCE SCANNER — returns array of "symbol|amount|address" for non-zero

declare -a FOUND_BALANCES=()
declare FOUND_NATIVE_AMOUNT=""

scan_contract_balances() {
    local chain="$1"
    local contract="$2"
    local rpc="${RPC_URLS[$chain]}"

    FOUND_BALANCES=()
    FOUND_NATIVE_AMOUNT=""

    echo -e "  ${DIM}Scanning balances...${NC}"

    # Native balance
    local native_hex
    native_hex=$(get_native_balance "$rpc" "$contract")
    local native_amount
    native_amount=$(hex_to_ether "$native_hex")

    if [ "$native_amount" != "0" ]; then
        FOUND_NATIVE_AMOUNT="$native_amount"
    fi

    # Token balances
    local tokens
    tokens=$(get_tokens_for_chain "$chain")

    while IFS=: read -r symbol addr; do
        local balance_hex
        balance_hex=$(get_token_balance "$rpc" "$addr" "$contract")

        if [ "$balance_hex" = "0x0" ] || [ "$balance_hex" = "0x" ] || [ -z "$balance_hex" ]; then
            continue
        fi

        local decimals
        decimals=$(get_token_decimals "$rpc" "$addr")
        local amount
        amount=$(hex_to_token_amount "$balance_hex" "$decimals")

        if [ "$amount" != "0" ]; then
            FOUND_BALANCES+=("${symbol}|${amount}|${addr}")
        fi
    done <<< "$tokens"
}

#  DISPLAY BALANCES TABLE

display_balances() {
    local chain="$1"
    local native="${NATIVE_NAMES[$chain]}"
    local color="${CHAIN_COLORS[$chain]}"

    local total_items=0

    if [ -n "$FOUND_NATIVE_AMOUNT" ]; then
        total_items=$((total_items + 1))
    fi
    total_items=$((total_items + ${#FOUND_BALANCES[@]}))

    if [ "$total_items" -eq 0 ]; then
        echo -e "  ${DIM}(no balances found)${NC}"
        return 1
    fi

    echo ""
    echo -e "  ${BOLD}  #   Token     Amount                    Address${NC}"
    print_separator

    local idx=1

    # Native
    if [ -n "$FOUND_NATIVE_AMOUNT" ]; then
        printf "  ${color}  %-3s${NC} ${WHITE}%-9s${NC} %-25s ${DIM}(native)${NC}\n" \
            "$idx" "$native" "$FOUND_NATIVE_AMOUNT"
        idx=$((idx + 1))
    fi

    # Tokens
    for entry in "${FOUND_BALANCES[@]}"; do
        IFS='|' read -r symbol amount addr <<< "$entry"
        printf "  ${color}  %-3s${NC} ${WHITE}%-9s${NC} %-25s ${DIM}%s${NC}\n" \
            "$idx" "$symbol" "$amount" "$addr"
        idx=$((idx + 1))
    done

    echo ""
    return 0
}

#  WITHDRAW SINGLE TOKEN

do_withdraw_token() {
    local chain="$1"
    local contract="$2"
    local contract_type="$3"  # arb or liq
    local token_idx="$4"      # 1-based index from display
    local rpc="${RPC_URLS[$chain]}"
    local chain_id="${CHAIN_IDS[$chain]}"

    local current_idx=1

    # Check if it's native
    if [ -n "$FOUND_NATIVE_AMOUNT" ]; then
        if [ "$token_idx" -eq "$current_idx" ]; then
            echo ""
            if [ "$contract_type" = "liq" ]; then
                local data="${WITHDRAW_ALL_SIG}0000000000000000000000000000000000000000000000000000000000000000"
                send_tx "$rpc" "$chain_id" "$contract" "$data" \
                    "withdrawAll(native) — $FOUND_NATIVE_AMOUNT ${NATIVE_NAMES[$chain]}"
            else
                local sig="$WITHDRAW_ETH_SIG"
                [ "$chain" = "bsc" ] && sig="$WITHDRAW_NATIVE_SIG"
                send_tx "$rpc" "$chain_id" "$contract" "$sig" \
                    "withdrawNative() — $FOUND_NATIVE_AMOUNT ${NATIVE_NAMES[$chain]}"
            fi
            return
        fi
        current_idx=$((current_idx + 1))
    fi

    # Token
    for entry in "${FOUND_BALANCES[@]}"; do
        if [ "$token_idx" -eq "$current_idx" ]; then
            IFS='|' read -r symbol amount addr <<< "$entry"
            local padded
                    padded=$(pad_address "$addr")
                    padded="${padded#0x}"
            echo ""

            if [ "$contract_type" = "liq" ]; then
                local data="${WITHDRAW_ALL_SIG}${padded}"
                send_tx "$rpc" "$chain_id" "$contract" "$data" "withdrawAll($symbol) — $amount"
            else
                local zero="0000000000000000000000000000000000000000000000000000000000000000"
                local data="${WITHDRAW_SIG}${padded}${zero}"
                send_tx "$rpc" "$chain_id" "$contract" "$data" "withdraw($symbol, 0=all) — $amount"
            fi
            return
        fi
        current_idx=$((current_idx + 1))
    done

    echo -e "  ${RED}Invalid index${NC}"
}

#  WITHDRAW ALL TOKENS

do_withdraw_all() {
    local chain="$1"
    local contract="$2"
    local contract_type="$3"
    local rpc="${RPC_URLS[$chain]}"
    local chain_id="${CHAIN_IDS[$chain]}"

    local total=0
    [ -n "$FOUND_NATIVE_AMOUNT" ] && total=$((total + 1))
    total=$((total + ${#FOUND_BALANCES[@]}))

    echo ""
    echo -e "  ${YELLOW}Withdrawing $total tokens...${NC}"
    echo ""

    # Native
    if [ -n "$FOUND_NATIVE_AMOUNT" ]; then
        if [ "$contract_type" = "liq" ]; then
            local data="${WITHDRAW_ALL_SIG}0000000000000000000000000000000000000000000000000000000000000000"
            send_tx "$rpc" "$chain_id" "$contract" "$data" \
                "withdrawAll(native) — $FOUND_NATIVE_AMOUNT ${NATIVE_NAMES[$chain]}" || true
        else
            local sig="$WITHDRAW_ETH_SIG"
            [ "$chain" = "bsc" ] && sig="$WITHDRAW_NATIVE_SIG"
            send_tx "$rpc" "$chain_id" "$contract" "$sig" \
                "withdrawNative() — $FOUND_NATIVE_AMOUNT ${NATIVE_NAMES[$chain]}" || true
        fi
    fi

    # Tokens
    for entry in "${FOUND_BALANCES[@]}"; do
        IFS='|' read -r symbol amount addr <<< "$entry"
        local padded
                    padded=$(pad_address "$addr")
                    padded="${padded#0x}"

        if [ "$contract_type" = "liq" ]; then
            local data="${WITHDRAW_ALL_SIG}${padded}"
            send_tx "$rpc" "$chain_id" "$contract" "$data" "withdrawAll($symbol) — $amount" || true
        else
            local zero="0000000000000000000000000000000000000000000000000000000000000000"
            local data="${WITHDRAW_SIG}${padded}${zero}"
            send_tx "$rpc" "$chain_id" "$contract" "$data" "withdraw($symbol, 0=all) — $amount" || true
        fi
    done

    echo ""
    echo -e "  ${GREEN}Done${NC}"
}

#  SCREEN: CONTRACT ACTION MENU

screen_contract_action() {
    local chain="$1"
    local contract="$2"
    local contract_type="$3"
    local type_label="$4"
    local color="${CHAIN_COLORS[$chain]}"

    while true; do
        clear_screen
        print_header

        echo -e "  ${color}${BOLD}${chain^^}${NC} — ${WHITE}${type_label}${NC}"
        echo -e "  ${DIM}Contract: $contract${NC}"
        print_separator

        scan_contract_balances "$chain" "$contract"

        if ! display_balances "$chain"; then
            echo ""
            echo -e "  ${DIM}Press Enter to go back...${NC}"
            read -r
            return
        fi

        local total_items=0
        [ -n "$FOUND_NATIVE_AMOUNT" ] && total_items=$((total_items + 1))
        total_items=$((total_items + ${#FOUND_BALANCES[@]}))

        print_separator
        echo ""
        echo -e "  ${BOLD}Actions:${NC}"
        echo -e "  ${GREEN}[1-$total_items]${NC}  Withdraw one token"
        echo -e "  ${YELLOW}[a]${NC}      Withdraw ALL tokens"
        echo -e "  ${DIM}[r]${NC}      Refresh balances"
        echo -e "  ${DIM}[b]${NC}      Back"
        echo ""

        local action
        read_choice ">" action

        case "$action" in
            [0-9]|[0-9][0-9])
                if [ "$action" -ge 1 ] && [ "$action" -le "$total_items" ] 2>/dev/null; then
                    # Get token info for confirm
                    echo ""
                    echo -ne "  ${YELLOW}Confirm withdrawal? [y/N]${NC} "
                    read -r confirm
                    if [ "$confirm" = "y" ] || [ "$confirm" = "Y" ]; then
                        do_withdraw_token "$chain" "$contract" "$contract_type" "$action"
                        echo ""
                        echo -e "  ${DIM}Press Enter to continue...${NC}"
                        read -r
                    fi
                else
                    echo -e "  ${RED}Invalid number${NC}"
                    sleep 1
                fi
                ;;
            a|A)
                echo ""
                echo -ne "  ${RED}${BOLD}Withdraw ALL $total_items tokens? [yes/N]${NC} "
                read -r confirm
                if [ "$confirm" = "yes" ]; then
                    do_withdraw_all "$chain" "$contract" "$contract_type"
                    echo ""
                    echo -e "  ${DIM}Press Enter to continue...${NC}"
                    read -r
                fi
                ;;
            r|R)
                continue
                ;;
            b|B|"")
                return
                ;;
            *)
                echo -e "  ${RED}Unknown action${NC}"
                sleep 0.5
                ;;
        esac
    done
}

#  SCREEN: SELECT CONTRACT TYPE (arb / liq)

screen_select_type() {
    local chain="$1"
    local color="${CHAIN_COLORS[$chain]}"

    local has_arb=false
    local has_liq=false
    [ -n "${ARB_CONTRACTS[$chain]+x}" ] && has_arb=true
    [ -n "${LIQ_CONTRACTS[$chain]+x}" ] && has_liq=true

    while true; do
        clear_screen
        print_header

        echo -e "  ${color}${BOLD}${chain^^}${NC} — Choose a contract:"
        print_separator
        echo ""

        local idx=1
        local options=()

        if [ "$has_arb" = true ]; then
            local addr="${ARB_CONTRACTS[$chain]}"
            echo -e "  ${GREEN}[$idx]${NC}  ${WHITE}Arbitrage bot${NC}"
            echo -e "       ${DIM}${addr}${NC}"
            options+=("arb")
            idx=$((idx + 1))
            echo ""
        fi

        if [ "$has_liq" = true ]; then
            local addr="${LIQ_CONTRACTS[$chain]}"
            echo -e "  ${GREEN}[$idx]${NC}  ${WHITE}Liquidation bot${NC}"
            echo -e "       ${DIM}${addr}${NC}"
            options+=("liq")
            idx=$((idx + 1))
            echo ""
        fi

        echo -e "  ${DIM}[b]${NC}  Back"
        echo ""

        local choice
        read_choice ">" choice

        case "$choice" in
            [0-9])
                local opt_idx=$((choice - 1))
                if [ "$opt_idx" -ge 0 ] && [ "$opt_idx" -lt "${#options[@]}" ] 2>/dev/null; then
                    local ctype="${options[$opt_idx]}"
                    local contract label

                    if [ "$ctype" = "arb" ]; then
                        contract="${ARB_CONTRACTS[$chain]}"
                        label="Arbitrage bot"
                    else
                        contract="${LIQ_CONTRACTS[$chain]}"
                        label="Liquidation bot"
                    fi

                    screen_contract_action "$chain" "$contract" "$ctype" "$label"
                else
                    echo -e "  ${RED}Invalid choice${NC}"
                    sleep 0.5
                fi
                ;;
            b|B|"")
                return
                ;;
            *)
                echo -e "  ${RED}Unknown option${NC}"
                sleep 0.5
                ;;
        esac
    done
}

#  SCREEN: OVERVIEW — all contracts summary

screen_overview() {
    clear_screen
    print_header
    echo -e "  ${BOLD}Scanning all contracts...${NC}"
    echo ""

    for chain in bsc avalanche sonic arbitrum; do
        local color="${CHAIN_COLORS[$chain]}"
        local native="${NATIVE_NAMES[$chain]}"
        local rpc="${RPC_URLS[$chain]}"

        echo -e "  ${color}${BOLD}${chain^^}${NC}"

        # Arb
        if [ -n "${ARB_CONTRACTS[$chain]+x}" ]; then
            local contract="${ARB_CONTRACTS[$chain]}"
            echo -ne "    Arbitrage  ${DIM}${contract:0:10}...${contract: -4}${NC}  "

            local found=""
            local native_hex
            native_hex=$(get_native_balance "$rpc" "$contract" 2>/dev/null || echo "0x0")
            local native_amount
            native_amount=$(hex_to_ether "$native_hex")
            [ "$native_amount" != "0" ] && found+="${native}: ${native_amount}  "

            local tokens
            tokens=$(get_tokens_for_chain "$chain")
            while IFS=: read -r symbol addr; do
                local bal
                bal=$(get_token_balance "$rpc" "$addr" "$contract" 2>/dev/null || echo "0x0")
                [ "$bal" = "0x0" ] || [ "$bal" = "0x" ] || [ -z "$bal" ] && continue
                local decimals
                decimals=$(get_token_decimals "$rpc" "$addr" 2>/dev/null || echo "18")
                local amount
                amount=$(hex_to_token_amount "$bal" "$decimals")
                [ "$amount" != "0" ] && found+="${symbol}: ${amount}  "
            done <<< "$tokens"

            if [ -n "$found" ]; then
                echo -e "${GREEN}${found}${NC}"
            else
                echo -e "${DIM}empty${NC}"
            fi
        fi

        # Liq
        if [ -n "${LIQ_CONTRACTS[$chain]+x}" ]; then
            local contract="${LIQ_CONTRACTS[$chain]}"
            echo -ne "    Liquidation ${DIM}${contract:0:10}...${contract: -4}${NC}  "

            local found=""
            local native_hex
            native_hex=$(get_native_balance "$rpc" "$contract" 2>/dev/null || echo "0x0")
            local native_amount
            native_amount=$(hex_to_ether "$native_hex")
            [ "$native_amount" != "0" ] && found+="${native}: ${native_amount}  "

            local tokens
            tokens=$(get_tokens_for_chain "$chain")
            while IFS=: read -r symbol addr; do
                local bal
                bal=$(get_token_balance "$rpc" "$addr" "$contract" 2>/dev/null || echo "0x0")
                [ "$bal" = "0x0" ] || [ "$bal" = "0x" ] || [ -z "$bal" ] && continue
                local decimals
                decimals=$(get_token_decimals "$rpc" "$addr" 2>/dev/null || echo "18")
                local amount
                amount=$(hex_to_token_amount "$bal" "$decimals")
                [ "$amount" != "0" ] && found+="${symbol}: ${amount}  "
            done <<< "$tokens"

            if [ -n "$found" ]; then
                echo -e "${GREEN}${found}${NC}"
            else
                echo -e "${DIM}empty${NC}"
            fi
        fi

        echo ""
    done
}

#  MAIN MENU

main_menu() {
    while true; do
        clear_screen
        print_header

        echo -e "  ${BOLD}Choose a chain:${NC}"
        echo ""
        echo -e "  ${YELLOW}[1]${NC}  ${YELLOW}BSC${NC}         (Arbitrage + Liquidation)"
        echo -e "  ${RED}[2]${NC}  ${RED}Avalanche${NC}   (Arbitrage + Liquidation)"
        echo -e "  ${BLUE}[3]${NC}  ${BLUE}Sonic${NC}       (Arbitrage + Liquidation)"
        echo -e "  ${CYAN}[4]${NC}  ${CYAN}Arbitrum${NC}    (Arbitrage)"
        echo ""
        print_separator
        echo ""
        echo -e "  ${MAGENTA}[s]${NC}  Show all balances"
        echo -e "  ${DIM}[q]${NC}  Exit"
        echo ""

        local choice
        read_choice ">" choice

        case "$choice" in
            1) screen_select_type "bsc" ;;
            2) screen_select_type "avalanche" ;;
            3) screen_select_type "sonic" ;;
            4) screen_contract_action "arbitrum" "${ARB_CONTRACTS[arbitrum]}" "arb" "Arbitrage bot" ;;
            s|S)
                screen_overview
                echo -e "  ${DIM}Press Enter to return to the menu...${NC}"
                read -r
                ;;
            q|Q) echo -e "  ${DIM}Bye${NC}"; exit 0 ;;
            *)   echo -e "  ${RED}Invalid choice${NC}"; sleep 0.5 ;;
        esac
    done
}

#  ENTRY POINT

main_menu
