"""
NEUROARB MarginFi Flash Loan Builder

Builds flash loan borrow/repay instructions for MarginFi on Solana.

MarginFi flash loans:
  - 0% fee (unlike Solend 0.01%)
  - Borrow and repay MUST be in the same transaction
  - borrow_begin -> your instructions -> borrow_end
  - If borrow_end fails (not enough to repay) -> entire TX reverts
  - Supported tokens: SOL, USDC, USDT, mSOL, stSOL, etc.

Program: MFv2hWf31Z9kbCa1snEPYctwafyhdvnV7FZnsebVacA
"""

from __future__ import annotations

import logging
import struct
from dataclasses import dataclass
from typing import Any, Optional

logger = logging.getLogger("neuroarb.solana.flash_loan_builder")


#  Constants

MARGINFI_PROGRAM_ID = "MFv2hWf31Z9kbCa1snEPYctwafyhdvnV7FZnsebVacA"

# MarginFi flash loan instruction discriminators (Anchor IDL)
# These are the first 8 bytes of sha256("global:lending_account_borrow")
# and sha256("global:lending_account_repay") truncated.
FLASH_BORROW_DISCRIMINATOR = bytes([
    0x4b, 0x53, 0x16, 0x7b, 0xfc, 0x8a, 0x8d, 0x12
])
FLASH_REPAY_DISCRIMINATOR = bytes([
    0x55, 0x1b, 0x9a, 0x49, 0xf5, 0xe9, 0xa2, 0x36
])

# Well-known MarginFi bank addresses for common tokens
# These are the lending pool bank accounts that hold reserves.
# In production, these should be fetched from the MarginFi API or on-chain.
MARGINFI_BANKS: dict[str, dict[str, str]] = {
    # USDC
    "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v": {
        "bank": "2s37akK2eyBbp8DZgCm7RtsaEz8eJP3Nxd4urLHQv7yB",
        "vault": "7jaiZR5Sk8hdYN9MxTpczTcwbWpb5WEoxSANuUwveuat",
        "vault_authority": "3uxNepDbmkDNq6JhRja5Z8QwbTrfmkKP8AKZV5chYDGG",
    },
    # SOL (Wrapped SOL)
    "So11111111111111111111111111111111111111112": {
        "bank": "CCKtUs6Cgwo4aaQUmBPmyoApH2gUDErxNZCAoD2sYNa6",
        "vault": "3t6pJLcH5exRzV4YYowfWHeP4ERGMfZwFmMB2LhJDFvR",
        "vault_authority": "DD3AeAssFvjqTvRTrRAtpfjkBF8FpVKnFuwnMLN9haXD",
    },
    # USDT
    "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB": {
        "bank": "HmpMfL8942u22htC4EMiWgLX931g3sacXFR6KjuLgKLV",
        "vault": "CqhgKAxBHsJS4eyLNtNbMjBr6zjBX6HK8NpmVqceRJe2",
        "vault_authority": "GMug4jmSezWgBpE33UFBwstMvreifib8hEaFr3Pmb8tJ",
    },
}

# System program IDs used in MarginFi CPI
TOKEN_PROGRAM_ID = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
SYSTEM_PROGRAM_ID = "11111111111111111111111111111111"


#  Data types

@dataclass(frozen=True)
class MarginFiAccounts:
    """Required accounts for a MarginFi flash loan instruction."""
    marginfi_group: str
    marginfi_account: str
    bank: str
    vault: str
    vault_authority: str
    token_account: str   # borrower's token account
    token_mint: str


#  FlashLoanBuilder

class FlashLoanBuilder:
    """
    Builds MarginFi flash loan borrow and repay instructions.

    MarginFi flash loans have 0% fee. The borrow and repay MUST occur
    within the same Solana transaction. If repay does not succeed,
    the entire transaction atomically reverts.

    Usage:
        builder = FlashLoanBuilder()
        accounts = await builder.get_marginfi_accounts(token_mint, rpc_client, borrower)
        borrow_ix = builder.build_flash_borrow_ix(token_mint, amount, accounts, borrower)
        repay_ix = builder.build_flash_repay_ix(token_mint, amount, accounts, borrower)
    """

    def __init__(
        self,
        program_id: str = MARGINFI_PROGRAM_ID,
    ) -> None:
        """
        Initialize the FlashLoanBuilder.

        Args:
            program_id: MarginFi program ID.
        """
        self._program_id = program_id
        # Cache for resolved bank accounts: mint -> MarginFiAccounts
        self._bank_cache: dict[str, MarginFiAccounts] = {}
        logger.info(
            "FlashLoanBuilder initialized",
            extra={"marginfi_program": self._program_id},
        )

    #  Account resolution

    async def get_marginfi_accounts(
        self,
        token_mint: str,
        rpc_client: Any,
        borrower: str = "",
    ) -> MarginFiAccounts:
        """
        Resolve all required MarginFi accounts for a flash loan.

        First checks the cache, then well-known bank map. If not found,
        queries on-chain data to find the bank for this token.

        Args:
            token_mint: SPL token mint address.
            rpc_client: Solana AsyncClient for RPC calls.
            borrower: Borrower's wallet pubkey string (required for ATA derivation).

        Returns:
            MarginFiAccounts with all required pubkeys.

        Raises:
            RuntimeError: If bank not found for the token.
            ValueError: If borrower is empty.
        """
        if not borrower:
            raise ValueError(
                "borrower pubkey is required for ATA derivation in get_marginfi_accounts"
            )

        # Check cache (keyed by mint+borrower since ATA depends on both)
        cache_key = f"{token_mint}:{borrower}"
        if cache_key in self._bank_cache:
            logger.info(
                "MarginFi accounts from cache",
                extra={"token_mint": token_mint[:12]},
            )
            return self._bank_cache[cache_key]

        # Check well-known banks first
        bank_info = MARGINFI_BANKS.get(token_mint)
        if bank_info is not None:
            # Derive the borrower's MarginFi account (PDA)
            marginfi_group = await self._get_marginfi_group(rpc_client)
            marginfi_account = await self._get_or_derive_marginfi_account(
                rpc_client, marginfi_group, borrower
            )
            # Derive borrower's ATA for this mint
            token_account = self._derive_ata(borrower, token_mint)

            accounts = MarginFiAccounts(
                marginfi_group=marginfi_group,
                marginfi_account=marginfi_account,
                bank=bank_info["bank"],
                vault=bank_info["vault"],
                vault_authority=bank_info["vault_authority"],
                token_account=token_account,
                token_mint=token_mint,
            )

            self._bank_cache[cache_key] = accounts

            logger.info(
                "MarginFi accounts resolved from known banks",
                extra={
                    "token_mint": token_mint[:12],
                    "bank": bank_info["bank"][:12],
                    "ata": token_account[:12],
                },
            )

            return accounts

        # Token not in well-known map -- query on-chain
        accounts = await self._resolve_bank_from_chain(rpc_client, token_mint, borrower)
        self._bank_cache[cache_key] = accounts
        return accounts

    #  Instruction builders

    def build_flash_borrow_ix(
        self,
        token_mint: str,
        amount: int,
        accounts: MarginFiAccounts,
        borrower: str,
    ) -> Any:
        """
        Build the MarginFi flash borrow instruction.

        This must be followed by swap instructions and then a flash repay
        instruction in the SAME transaction.

        Args:
            token_mint: Token mint to borrow.
            amount: Amount to borrow in smallest units.
            accounts: Resolved MarginFi account addresses.
            borrower: Borrower's wallet pubkey (signer).

        Returns:
            solders.instruction.Instruction object.
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]
        from solders.instruction import Instruction, AccountMeta  # type: ignore[import-untyped]

        if amount <= 0:
            raise ValueError(f"Flash borrow amount must be positive, got {amount}")

        # Instruction data: discriminator (8 bytes) + amount (u64, 8 bytes)
        data = FLASH_BORROW_DISCRIMINATOR + struct.pack("<Q", amount)

        account_metas = [
            # 0: MarginFi group
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.marginfi_group),
                is_signer=False,
                is_writable=False,
            ),
            # 1: MarginFi account (borrower's account in marginfi)
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.marginfi_account),
                is_signer=False,
                is_writable=True,
            ),
            # 2: Signer / authority
            AccountMeta(
                pubkey=Pubkey.from_string(borrower),
                is_signer=True,
                is_writable=False,
            ),
            # 3: Bank
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.bank),
                is_signer=False,
                is_writable=True,
            ),
            # 4: Bank vault (token account holding reserves)
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.vault),
                is_signer=False,
                is_writable=True,
            ),
            # 5: Borrower's token account (receives borrowed tokens)
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.token_account),
                is_signer=False,
                is_writable=True,
            ),
            # 6: Vault authority PDA
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.vault_authority),
                is_signer=False,
                is_writable=False,
            ),
            # 7: Token program
            AccountMeta(
                pubkey=Pubkey.from_string(TOKEN_PROGRAM_ID),
                is_signer=False,
                is_writable=False,
            ),
        ]

        ix = Instruction(
            program_id=Pubkey.from_string(self._program_id),
            accounts=account_metas,
            data=data,
        )

        logger.info(
            "Built flash borrow instruction",
            extra={
                "token_mint": token_mint[:12],
                "amount": amount,
                "bank": accounts.bank[:12],
            },
        )

        return ix

    def build_flash_repay_ix(
        self,
        token_mint: str,
        amount: int,
        accounts: MarginFiAccounts,
        borrower: str,
    ) -> Any:
        """
        Build the MarginFi flash repay instruction.

        This must come AFTER the borrow instruction and all swap instructions
        in the same transaction. If the borrower does not have enough tokens
        to repay, the entire transaction reverts.

        MarginFi flash loans are 0% fee, so repay amount == borrow amount.

        Args:
            token_mint: Token mint to repay.
            amount: Amount to repay (same as borrowed, 0% fee).
            accounts: Same MarginFi accounts as the borrow instruction.
            borrower: Borrower's wallet pubkey (signer).

        Returns:
            solders.instruction.Instruction object.
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]
        from solders.instruction import Instruction, AccountMeta  # type: ignore[import-untyped]

        if amount <= 0:
            raise ValueError(f"Flash repay amount must be positive, got {amount}")

        # Instruction data: discriminator (8 bytes) + amount (u64, 8 bytes)
        data = FLASH_REPAY_DISCRIMINATOR + struct.pack("<Q", amount)

        account_metas = [
            # 0: MarginFi group
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.marginfi_group),
                is_signer=False,
                is_writable=False,
            ),
            # 1: MarginFi account
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.marginfi_account),
                is_signer=False,
                is_writable=True,
            ),
            # 2: Signer / authority
            AccountMeta(
                pubkey=Pubkey.from_string(borrower),
                is_signer=True,
                is_writable=False,
            ),
            # 3: Bank
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.bank),
                is_signer=False,
                is_writable=True,
            ),
            # 4: Bank vault
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.vault),
                is_signer=False,
                is_writable=True,
            ),
            # 5: Borrower's token account (repay from here)
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.token_account),
                is_signer=False,
                is_writable=True,
            ),
            # 6: Vault authority PDA
            AccountMeta(
                pubkey=Pubkey.from_string(accounts.vault_authority),
                is_signer=False,
                is_writable=False,
            ),
            # 7: Token program
            AccountMeta(
                pubkey=Pubkey.from_string(TOKEN_PROGRAM_ID),
                is_signer=False,
                is_writable=False,
            ),
        ]

        ix = Instruction(
            program_id=Pubkey.from_string(self._program_id),
            accounts=account_metas,
            data=data,
        )

        logger.info(
            "Built flash repay instruction",
            extra={
                "token_mint": token_mint[:12],
                "amount": amount,
                "bank": accounts.bank[:12],
            },
        )

        return ix

    #  Internal helpers

    async def _get_marginfi_group(self, rpc_client: Any) -> str:
        """
        Get the main MarginFi group account address.

        MarginFi V2 has a single main group for all lending markets.

        Args:
            rpc_client: Solana AsyncClient.

        Returns:
            MarginFi group pubkey string.
        """
        # The main MarginFi V2 group is a well-known address
        # This is the production mainnet group.
        return "4qp6Fx6tnZkY5Wropq9wUYgtFxXKwE6viZxFHg3rdAG8"

    async def _get_or_derive_marginfi_account(
        self,
        rpc_client: Any,
        marginfi_group: str,
        borrower: str,
    ) -> str:
        """
        Get the borrower's MarginFi account by querying on-chain.

        Filters program accounts by the MarginFi group and borrower authority.
        The borrower must have initialized a MarginFi account beforehand
        via the MarginFi UI or CLI.

        Args:
            rpc_client: Solana AsyncClient.
            marginfi_group: MarginFi group pubkey.
            borrower: Borrower's wallet pubkey.

        Returns:
            MarginFi account pubkey string.

        Raises:
            RuntimeError: If the account does not exist on-chain.
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]

        program_pk = Pubkey.from_string(self._program_id)

        # MarginFi account layout:
        #   offset 0:  8 bytes discriminator
        #   offset 8:  32 bytes group
        #   offset 40: 32 bytes authority (borrower)
        # Filter by group AND authority to find this borrower's account
        try:
            resp = await rpc_client.get_program_accounts(
                program_pk,
                encoding="base64",
                filters=[
                    {"memcmp": {"offset": 8, "bytes": marginfi_group}},
                    {"memcmp": {"offset": 40, "bytes": borrower}},
                    {"dataSize": 2048},
                ],
            )
        except Exception as exc:
            raise RuntimeError(
                f"Failed to query MarginFi accounts for borrower "
                f"{borrower[:12]}..: {exc}"
            ) from exc

        if resp.value:
            account = resp.value[0]
            logger.info(
                "MarginFi account found",
                extra={
                    "account": str(account.pubkey)[:12],
                    "borrower": borrower[:12],
                },
            )
            return str(account.pubkey)

        raise RuntimeError(
            f"No MarginFi account found for borrower {borrower[:12]}.. "
            f"in group {marginfi_group[:12]}.. "
            f"Initialize one first via MarginFi UI or CLI."
        )

    @staticmethod
    def _derive_ata(owner: str, mint: str) -> str:
        """
        Derive the Associated Token Account (ATA) address for an owner and mint.

        Uses the standard SPL ATA derivation:
          PDA = findProgramAddress(
              [owner, TOKEN_PROGRAM_ID, mint],
              ASSOCIATED_TOKEN_PROGRAM_ID,
          )

        Args:
            owner: Wallet owner pubkey string.
            mint: SPL token mint pubkey string.

        Returns:
            ATA pubkey string.
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]

        ASSOCIATED_TOKEN_PROGRAM = Pubkey.from_string(
            "ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL"
        )
        TOKEN_PROG = Pubkey.from_string(TOKEN_PROGRAM_ID)

        owner_pk = Pubkey.from_string(owner)
        mint_pk = Pubkey.from_string(mint)

        ata, _bump = Pubkey.find_program_address(
            seeds=[
                bytes(owner_pk),
                bytes(TOKEN_PROG),
                bytes(mint_pk),
            ],
            program_id=ASSOCIATED_TOKEN_PROGRAM,
        )

        return str(ata)

    async def _resolve_bank_from_chain(
        self,
        rpc_client: Any,
        token_mint: str,
        borrower: str = "",
    ) -> MarginFiAccounts:
        """
        Resolve MarginFi bank accounts from on-chain data for unknown tokens.

        Queries the MarginFi program accounts to find the bank
        corresponding to the given token mint.

        Args:
            rpc_client: Solana AsyncClient.
            token_mint: SPL token mint to find bank for.

        Returns:
            MarginFiAccounts with resolved addresses.

        Raises:
            RuntimeError: If no bank found for this token.
        """
        from solders.pubkey import Pubkey  # type: ignore[import-untyped]

        program_pk = Pubkey.from_string(self._program_id)

        # MarginFi banks have the token mint stored at a known offset
        # in their account data. We use memcmp filter to find the right bank.
        #
        # Bank account layout (simplified):
        #   offset 0:  8 bytes discriminator
        #   offset 8:  32 bytes group
        #   offset 40: 32 bytes mint
        #   offset 72: ... (vault, vault_authority, etc.)
        mint_bytes = bytes(Pubkey.from_string(token_mint))

        try:
            resp = await rpc_client.get_program_accounts(
                program_pk,
                encoding="base64",
                filters=[
                    {"memcmp": {"offset": 40, "bytes": token_mint}},
                    {"dataSize": 304},  # MarginFi bank account size
                ],
            )
        except Exception as exc:
            raise RuntimeError(
                f"Failed to query MarginFi banks for mint {token_mint[:12]}..: {exc}"
            ) from exc

        if not resp.value:
            raise RuntimeError(
                f"No MarginFi bank found for token {token_mint}. "
                f"This token may not be supported for flash loans."
            )

        bank_account = resp.value[0]
        bank_pubkey = str(bank_account.pubkey)

        # Parse vault and vault_authority from bank data
        import base64
        data = base64.b64decode(bank_account.account.data[0])

        # Vault is at offset 72 (32 bytes)
        vault_bytes = data[72:104]
        vault_pk = str(Pubkey.from_bytes(vault_bytes))

        # Vault authority is at offset 104 (32 bytes)
        vault_auth_bytes = data[104:136]
        vault_auth_pk = str(Pubkey.from_bytes(vault_auth_bytes))

        # Group is at offset 8 (32 bytes)
        group_bytes = data[8:40]
        group_pk = str(Pubkey.from_bytes(group_bytes))

        marginfi_account = await self._get_or_derive_marginfi_account(
            rpc_client, group_pk, borrower
        )
        token_account = self._derive_ata(borrower, token_mint)

        accounts = MarginFiAccounts(
            marginfi_group=group_pk,
            marginfi_account=marginfi_account,
            bank=bank_pubkey,
            vault=vault_pk,
            vault_authority=vault_auth_pk,
            token_account=token_account,
            token_mint=token_mint,
        )

        logger.info(
            "MarginFi bank resolved from chain",
            extra={
                "token_mint": token_mint[:12],
                "bank": bank_pubkey[:12],
                "vault": vault_pk[:12],
            },
        )

        return accounts
