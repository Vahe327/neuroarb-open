use anchor_lang::prelude::*;
use anchor_spl::token::{self, Token, TokenAccount, Transfer};

declare_id!("11111111111111111111111111111111");

const MAX_HOPS: u8 = 5;

const MAX_SNAPSHOT_AGE: i64 = 60;

const BOT_STATE_SPACE_BUFFER: usize = 64;

#[program]
pub mod flash_arbitrage {
    use super::*;

    pub fn initialize(ctx: Context<Initialize>) -> Result<()> {
        let state = &mut ctx.accounts.bot_state;
        state.owner = ctx.accounts.owner.key();
        state.brain = ctx.accounts.owner.key();
        state.total_trades = 0;
        state.total_profit = 0;
        state.is_paused = false;
        state.version = 1;
        state.bump = ctx.bumps.bot_state;

        emit!(BotInitialized {
            owner: state.owner,
            timestamp: Clock::get()?.unix_timestamp,
        });

        msg!("Flash Arbitrage Bot initialized. Owner: {}", state.owner);
        Ok(())
    }

    pub fn verify_profit(
        ctx: Context<VerifyProfit>,
        min_profit: u64,
        expected_profit: u64,
        route_hops: u8,
    ) -> Result<()> {
        require!(
            route_hops > 0 && route_hops <= MAX_HOPS,
            ErrorCode::TooManyHops
        );

        let state = &mut ctx.accounts.bot_state;

        require!(!state.is_paused, ErrorCode::BotPaused);
        require!(
            ctx.accounts.authority.key() == state.owner ||
            ctx.accounts.authority.key() == state.brain,
            ErrorCode::Unauthorized
        );

        let snapshot = &ctx.accounts.trade_snapshot;

        let now = Clock::get()?.unix_timestamp;
        require!(
            now - snapshot.timestamp < MAX_SNAPSHOT_AGE,
            ErrorCode::TradeExpired
        );

        let current_balance = ctx.accounts.profit_token_account.amount;
        let profit = current_balance
            .checked_sub(snapshot.balance_before)
            .ok_or(ErrorCode::InsufficientProfit)?;

        require!(profit >= min_profit, ErrorCode::InsufficientProfit);

        state.total_trades = state.total_trades
            .checked_add(1)
            .ok_or(ErrorCode::Overflow)?;
        state.total_profit = state.total_profit
            .checked_add(profit as u128)
            .ok_or(ErrorCode::Overflow)?;

        emit!(TradeCompleted {
            trade_id: snapshot.trade_id,
            profit,
            expected_profit,
            route_hops,
            timestamp: now,
        });

        msg!(
            "Trade #{}: profit={} (expected={}), hops={}",
            state.total_trades, profit, expected_profit, route_hops
        );

        Ok(())
    }

    pub fn verify_and_withdraw(
        ctx: Context<VerifyAndWithdraw>,
        min_profit: u64,
        route_hops: u8,
    ) -> Result<()> {
        require!(
            route_hops > 0 && route_hops <= MAX_HOPS,
            ErrorCode::TooManyHops
        );

        let state = &mut ctx.accounts.bot_state;

        require!(!state.is_paused, ErrorCode::BotPaused);
        require!(
            ctx.accounts.authority.key() == state.owner ||
            ctx.accounts.authority.key() == state.brain,
            ErrorCode::Unauthorized
        );

        let snapshot = &ctx.accounts.trade_snapshot;

        let now = Clock::get()?.unix_timestamp;
        require!(
            now - snapshot.timestamp < MAX_SNAPSHOT_AGE,
            ErrorCode::TradeExpired
        );

        let profit_balance = ctx.accounts.bot_token_account.amount;

        let profit = profit_balance
            .checked_sub(snapshot.balance_before)
            .ok_or(ErrorCode::InsufficientProfit)?;

        require!(profit >= min_profit, ErrorCode::InsufficientProfit);

        let owner_key = state.owner;
        let seeds = &[
            b"bot_state".as_ref(),
            owner_key.as_ref(),
            &[state.bump],
        ];
        let signer = &[&seeds[..]];

        let transfer_ctx = CpiContext::new_with_signer(
            ctx.accounts.token_program.to_account_info(),
            Transfer {
                from: ctx.accounts.bot_token_account.to_account_info(),
                to: ctx.accounts.owner_token_account.to_account_info(),
                authority: ctx.accounts.bot_state.to_account_info(),
            },
            signer,
        );

        token::transfer(transfer_ctx, profit)?;

        state.total_trades = state.total_trades
            .checked_add(1)
            .ok_or(ErrorCode::Overflow)?;
        state.total_profit = state.total_profit
            .checked_add(profit as u128)
            .ok_or(ErrorCode::Overflow)?;

        emit!(TradeCompleted {
            trade_id: snapshot.trade_id,
            profit,
            expected_profit: 0,
            route_hops,
            timestamp: now,
        });

        msg!(
            "Trade #{}: profit={} withdrawn to owner, hops={}",
            state.total_trades, profit, route_hops
        );

        Ok(())
    }

    pub fn pre_trade_snapshot(
        ctx: Context<PreTradeSnapshot>,
        trade_id: u64,
    ) -> Result<()> {
        let snapshot = &mut ctx.accounts.trade_snapshot;

        let state = &ctx.accounts.bot_state;
        require!(!state.is_paused, ErrorCode::BotPaused);
        require!(
            ctx.accounts.authority.key() == state.owner ||
            ctx.accounts.authority.key() == state.brain,
            ErrorCode::Unauthorized
        );

        snapshot.trade_id = trade_id;
        snapshot.token_mint = ctx.accounts.token_account.mint;
        snapshot.balance_before = ctx.accounts.token_account.amount;
        snapshot.timestamp = Clock::get()?.unix_timestamp;
        snapshot.authority = ctx.accounts.authority.key();
        snapshot.bump = ctx.bumps.trade_snapshot;

        emit!(SnapshotCreated {
            trade_id,
            token_mint: snapshot.token_mint,
            balance_before: snapshot.balance_before,
            timestamp: snapshot.timestamp,
        });

        msg!(
            "Snapshot: trade={}, balance_before={}",
            trade_id, snapshot.balance_before
        );

        Ok(())
    }

    pub fn post_trade_verify(
        ctx: Context<PostTradeVerify>,
        min_profit: u64,
        route_hops: u8,
    ) -> Result<()> {
        require!(
            route_hops > 0 && route_hops <= MAX_HOPS,
            ErrorCode::TooManyHops
        );

        let state = &mut ctx.accounts.bot_state;
        let snapshot = &ctx.accounts.trade_snapshot;

        require!(!state.is_paused, ErrorCode::BotPaused);
        require!(
            ctx.accounts.authority.key() == state.owner ||
            ctx.accounts.authority.key() == state.brain,
            ErrorCode::Unauthorized
        );

        let now = Clock::get()?.unix_timestamp;
        require!(
            now - snapshot.timestamp < MAX_SNAPSHOT_AGE,
            ErrorCode::TradeExpired
        );

        let balance_after = ctx.accounts.token_account.amount;
        let balance_before = snapshot.balance_before;

        let profit = balance_after
            .checked_sub(balance_before)
            .ok_or(ErrorCode::NoProfitDetected)?;

        require!(profit > 0, ErrorCode::NoProfitDetected);
        require!(profit >= min_profit, ErrorCode::InsufficientProfit);

        state.total_trades = state.total_trades
            .checked_add(1)
            .ok_or(ErrorCode::Overflow)?;
        state.total_profit = state.total_profit
            .checked_add(profit as u128)
            .ok_or(ErrorCode::Overflow)?;

        emit!(TradeCompleted {
            trade_id: snapshot.trade_id,
            profit,
            expected_profit: 0,
            route_hops,
            timestamp: now,
        });

        msg!(
            "Trade #{}: before={}, after={}, profit={}, hops={}",
            state.total_trades, balance_before, balance_after, profit, route_hops
        );

        Ok(())
    }

    pub fn set_brain(ctx: Context<AdminAction>, new_brain: Pubkey) -> Result<()> {
        let state = &mut ctx.accounts.bot_state;

        state.brain = new_brain;
        msg!("Brain updated to: {}", new_brain);
        Ok(())
    }

    pub fn pause(ctx: Context<AdminAction>) -> Result<()> {
        let state = &mut ctx.accounts.bot_state;

        state.is_paused = true;
        msg!("Bot PAUSED");
        Ok(())
    }

    pub fn unpause(ctx: Context<AdminAction>) -> Result<()> {
        let state = &mut ctx.accounts.bot_state;

        state.is_paused = false;
        msg!("Bot UNPAUSED");
        Ok(())
    }

    pub fn withdraw_token(
        ctx: Context<WithdrawToken>,
        amount: u64,
    ) -> Result<()> {
        let state = &ctx.accounts.bot_state;
        let owner_key = state.owner;

        let seeds = &[
            b"bot_state".as_ref(),
            owner_key.as_ref(),
            &[state.bump],
        ];
        let signer = &[&seeds[..]];

        let transfer_ctx = CpiContext::new_with_signer(
            ctx.accounts.token_program.to_account_info(),
            Transfer {
                from: ctx.accounts.bot_token_account.to_account_info(),
                to: ctx.accounts.owner_token_account.to_account_info(),
                authority: ctx.accounts.bot_state.to_account_info(),
            },
            signer,
        );

        token::transfer(transfer_ctx, amount)?;
        msg!("Withdrawn {} tokens to owner", amount);
        Ok(())
    }

    pub fn withdraw_sol(ctx: Context<WithdrawSol>, amount: u64) -> Result<()> {
        let rent = Rent::get()?;
        let data_len = ctx.accounts.bot_state.to_account_info().data_len();
        let min_balance = rent.minimum_balance(data_len);
        let current_lamports = ctx.accounts.bot_state.to_account_info().lamports();

        let remaining = current_lamports
            .checked_sub(amount)
            .ok_or(ErrorCode::InsufficientRentExemption)?;

        require!(
            remaining >= min_balance,
            ErrorCode::InsufficientRentExemption
        );

        **ctx.accounts.bot_state.to_account_info().try_borrow_mut_lamports()? -= amount;
        **ctx.accounts.owner.to_account_info().try_borrow_mut_lamports()? += amount;

        msg!("Withdrawn {} SOL lamports to owner", amount);
        Ok(())
    }
}

#[account]
pub struct BotState {
    pub owner: Pubkey,
    pub brain: Pubkey,
    pub total_trades: u64,
    pub total_profit: u128,
    pub is_paused: bool,
    pub version: u8,
    pub bump: u8,
}

impl BotState {
    pub const SPACE: usize = 8 + 32 + 32 + 8 + 16 + 1 + 1 + 1 + BOT_STATE_SPACE_BUFFER;
}

#[account]
pub struct TradeSnapshot {
    pub trade_id: u64,
    pub token_mint: Pubkey,
    pub balance_before: u64,
    pub timestamp: i64,
    pub authority: Pubkey,
    pub bump: u8,
}

impl TradeSnapshot {
    pub const SPACE: usize = 8 + 8 + 32 + 8 + 8 + 32 + 1;
}

#[event]
pub struct BotInitialized {
    pub owner: Pubkey,
    pub timestamp: i64,
}

#[event]
pub struct TradeCompleted {
    pub trade_id: u64,
    pub profit: u64,
    pub expected_profit: u64,
    pub route_hops: u8,
    pub timestamp: i64,
}

#[event]
pub struct SnapshotCreated {
    pub trade_id: u64,
    pub token_mint: Pubkey,
    pub balance_before: u64,
    pub timestamp: i64,
}

#[derive(Accounts)]
pub struct Initialize<'info> {
    #[account(
        init,
        payer = owner,
        space = BotState::SPACE,
        seeds = [b"bot_state", owner.key().as_ref()],
        bump
    )]
    pub bot_state: Account<'info, BotState>,

    #[account(mut)]
    pub owner: Signer<'info>,

    pub system_program: Program<'info, System>,
}

#[derive(Accounts)]
pub struct VerifyProfit<'info> {
    #[account(
        mut,
        seeds = [b"bot_state", bot_state.owner.as_ref()],
        bump = bot_state.bump,
    )]
    pub bot_state: Account<'info, BotState>,

    pub authority: Signer<'info>,

    #[account(
        seeds = [b"snapshot", trade_snapshot.authority.as_ref(), &trade_snapshot.trade_id.to_le_bytes()],
        bump = trade_snapshot.bump,
        constraint = profit_token_account.mint == trade_snapshot.token_mint @ ErrorCode::MintMismatch,
    )]
    pub trade_snapshot: Account<'info, TradeSnapshot>,

    #[account(
        constraint = profit_token_account.owner == bot_state.key() @ ErrorCode::Unauthorized,
    )]
    pub profit_token_account: Account<'info, TokenAccount>,
}

#[derive(Accounts)]
pub struct VerifyAndWithdraw<'info> {
    #[account(
        mut,
        seeds = [b"bot_state", bot_state.owner.as_ref()],
        bump = bot_state.bump,
    )]
    pub bot_state: Account<'info, BotState>,

    pub authority: Signer<'info>,

    #[account(
        mut,
        close = owner,
        seeds = [b"snapshot", trade_snapshot.authority.as_ref(), &trade_snapshot.trade_id.to_le_bytes()],
        bump = trade_snapshot.bump,
        constraint = bot_token_account.mint == trade_snapshot.token_mint @ ErrorCode::MintMismatch,
    )]
    pub trade_snapshot: Account<'info, TradeSnapshot>,

    #[account(
        mut,
        constraint = bot_token_account.owner == bot_state.key() @ ErrorCode::Unauthorized,
    )]
    pub bot_token_account: Account<'info, TokenAccount>,

    #[account(
        mut,
        constraint = owner_token_account.owner == bot_state.owner @ ErrorCode::Unauthorized,
        constraint = owner_token_account.mint == bot_token_account.mint @ ErrorCode::MintMismatch,
    )]
    pub owner_token_account: Account<'info, TokenAccount>,

    /// CHECK: Owner account to receive rent refund from closed snapshot.

    #[account(
        mut,
        constraint = owner.key() == bot_state.owner @ ErrorCode::Unauthorized,
    )]
    pub owner: SystemAccount<'info>,

    pub token_program: Program<'info, Token>,
}

#[derive(Accounts)]
#[instruction(trade_id: u64)]
pub struct PreTradeSnapshot<'info> {
    #[account(
        seeds = [b"bot_state", bot_state.owner.as_ref()],
        bump = bot_state.bump,
    )]
    pub bot_state: Account<'info, BotState>,

    #[account(
        init,
        payer = authority,
        space = TradeSnapshot::SPACE,
        seeds = [b"snapshot", authority.key().as_ref(), &trade_id.to_le_bytes()],
        bump,
    )]
    pub trade_snapshot: Account<'info, TradeSnapshot>,

    #[account(
        constraint = token_account.owner == bot_state.key() @ ErrorCode::Unauthorized,
    )]
    pub token_account: Account<'info, TokenAccount>,

    #[account(mut)]
    pub authority: Signer<'info>,

    pub system_program: Program<'info, System>,
}

#[derive(Accounts)]
pub struct PostTradeVerify<'info> {
    #[account(
        mut,
        seeds = [b"bot_state", bot_state.owner.as_ref()],
        bump = bot_state.bump,
    )]
    pub bot_state: Account<'info, BotState>,

    #[account(
        mut,
        close = owner,
        seeds = [b"snapshot", trade_snapshot.authority.as_ref(), &trade_snapshot.trade_id.to_le_bytes()],
        bump = trade_snapshot.bump,
        constraint = token_account.mint == trade_snapshot.token_mint @ ErrorCode::MintMismatch,
    )]
    pub trade_snapshot: Account<'info, TradeSnapshot>,

    #[account(
        constraint = token_account.owner == bot_state.key() @ ErrorCode::Unauthorized,
    )]
    pub token_account: Account<'info, TokenAccount>,

    #[account(mut)]
    pub authority: Signer<'info>,

    /// CHECK: Owner account to receive rent refund from closed snapshot.
    #[account(
        mut,
        constraint = owner.key() == bot_state.owner @ ErrorCode::Unauthorized,
    )]
    pub owner: SystemAccount<'info>,
}

#[derive(Accounts)]
pub struct AdminAction<'info> {
    #[account(
        mut,
        seeds = [b"bot_state", owner.key().as_ref()],
        bump = bot_state.bump,
        has_one = owner @ ErrorCode::Unauthorized,
    )]
    pub bot_state: Account<'info, BotState>,

    pub owner: Signer<'info>,
}

#[derive(Accounts)]
pub struct WithdrawToken<'info> {
    #[account(
        seeds = [b"bot_state", owner.key().as_ref()],
        bump = bot_state.bump,
        has_one = owner @ ErrorCode::Unauthorized,
    )]
    pub bot_state: Account<'info, BotState>,

    #[account(
        mut,
        constraint = bot_token_account.owner == bot_state.key() @ ErrorCode::Unauthorized,
    )]
    pub bot_token_account: Account<'info, TokenAccount>,

    #[account(
        mut,
        constraint = owner_token_account.owner == bot_state.owner @ ErrorCode::Unauthorized,
        constraint = owner_token_account.mint == bot_token_account.mint @ ErrorCode::MintMismatch,
    )]
    pub owner_token_account: Account<'info, TokenAccount>,

    pub owner: Signer<'info>,
    pub token_program: Program<'info, Token>,
}

#[derive(Accounts)]
pub struct WithdrawSol<'info> {
    #[account(
        mut,
        seeds = [b"bot_state", owner.key().as_ref()],
        bump = bot_state.bump,
        has_one = owner @ ErrorCode::Unauthorized,
    )]
    pub bot_state: Account<'info, BotState>,

    #[account(mut)]
    pub owner: Signer<'info>,
}

#[error_code]
pub enum ErrorCode {
    #[msg("Unauthorized: not owner or brain")]
    Unauthorized,

    #[msg("Bot is paused")]
    BotPaused,

    #[msg("Insufficient profit: trade not profitable enough")]
    InsufficientProfit,

    #[msg("No profit detected: balance after <= balance before")]
    NoProfitDetected,

    #[msg("Trade expired: snapshot too old")]
    TradeExpired,

    #[msg("Invalid route: hops must be 1-5")]
    TooManyHops,

    #[msg("Token mint mismatch between accounts")]
    MintMismatch,

    #[msg("Withdrawal would break rent exemption")]
    InsufficientRentExemption,

    #[msg("Arithmetic overflow")]
    Overflow,
}
