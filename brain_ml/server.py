
import logging
import os
import signal
import sys
import time
from concurrent import futures

import grpc
import numpy as np

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "proto"))

from brain_ml.config import BrainConfig
from brain_ml.brain_core import BrainCore
from brain_ml.proto import brain_pb2, brain_pb2_grpc
from brain_ml.utils.features import safe_float

logger = logging.getLogger("brain_ml")


class BrainMLServicer(brain_pb2_grpc.BrainMLServicer):

    def __init__(self, brain: BrainCore):
        self.brain = brain


    def TrainOnOpportunity(self, request, context):
        try:
            result = self.brain.train_on_opportunity(
                key=request.key,
                chain=request.chain,
                opp_type=request.type,
                tokens=list(request.tokens),
                dexes=list(request.dexes),
                spread_pct=safe_float(request.spread_pct),
                estimated_profit_usd=safe_float(request.estimated_profit_usd),
                liquidity_usd=safe_float(request.liquidity_usd),
                gas_price_gwei=safe_float(request.gas_price_gwei),
                timestamp_ms=request.timestamp_ms,
                duration_ms=request.duration_ms,
                detection_count=request.detection_count,
                is_expired=request.is_expired,
            )
            logger.info(
                "TrainOnOpportunity: chain=%s, spread=%.2f%%, profit=$%.2f, expired=%s, total=%d",
                request.chain,
                safe_float(request.spread_pct),
                safe_float(request.estimated_profit_usd),
                request.is_expired,
                result["total_trained"],
            )
            return brain_pb2.TrainResponse(
                accepted=result["accepted"],
                buffer_size=result["buffer_size"],
                total_trained=result["total_trained"],
            )
        except Exception as e:
            logger.error(f"TrainOnOpportunity error: {e}")
            return brain_pb2.TrainResponse(accepted=False, message=str(e))

    def TrainOnTradeResult(self, request, context):
        try:
            result = self.brain.train_on_trade_result(
                opportunity_key=request.opportunity_key,
                chain=request.chain,
                opp_type=request.type,
                tokens=list(request.tokens),
                dexes=list(request.dexes),
                success=request.success,
                expected_profit_usd=safe_float(request.expected_profit_usd),
                actual_profit_usd=safe_float(request.actual_profit_usd),
                expected_slippage=safe_float(request.expected_slippage),
                actual_slippage=safe_float(request.actual_slippage),
                gas_used=safe_float(request.gas_used),
                gas_price_gwei=safe_float(request.gas_price_gwei),
                execution_time_ms=request.execution_time_ms,
                failure_reason=request.failure_reason,
                timestamp_ms=request.timestamp_ms,
                spread_pct=safe_float(getattr(request, "spread_pct", 0)),
                liquidity_usd=safe_float(getattr(request, "liquidity_usd", 0)),
                pool_reserve_usd=safe_float(getattr(request, "pool_reserve_usd", 0)),
                honeypot_result=getattr(request, "honeypot_result", ""),
            )
            return brain_pb2.TrainResponse(
                accepted=result["accepted"],
                buffer_size=result["buffer_size"],
                total_trained=result["total_trained"],
            )
        except Exception as e:
            logger.error(f"TrainOnTradeResult error: {e}")
            return brain_pb2.TrainResponse(accepted=False, message=str(e))

    def TrainOnSimulation(self, request, context):
        try:
            result = self.brain.train_on_simulation(
                opportunity_key=request.opportunity_key,
                chain=request.chain,
                tokens=list(request.tokens),
                dexes=list(request.dexes),
                would_succeed=request.would_succeed,
                simulated_profit_usd=safe_float(request.simulated_profit_usd),
                simulated_slippage=safe_float(request.simulated_slippage),
                simulated_gas=safe_float(request.simulated_gas),
                error_message=request.error_message,
                timestamp_ms=request.timestamp_ms,
            )
            return brain_pb2.TrainResponse(
                accepted=result["accepted"],
                buffer_size=result["buffer_size"],
                total_trained=result["total_trained"],
            )
        except Exception as e:
            logger.error(f"TrainOnSimulation error: {e}")
            return brain_pb2.TrainResponse(accepted=False, message=str(e))

    def TrainBatch(self, request, context):
        try:
            total = 0
            for opp in request.opportunities:
                self.brain.train_on_opportunity(
                    key=opp.key, chain=opp.chain, opp_type=opp.type,
                    tokens=list(opp.tokens), dexes=list(opp.dexes),
                    spread_pct=safe_float(opp.spread_pct),
                    estimated_profit_usd=safe_float(opp.estimated_profit_usd),
                    liquidity_usd=safe_float(opp.liquidity_usd),
                    gas_price_gwei=safe_float(opp.gas_price_gwei),
                    timestamp_ms=opp.timestamp_ms, duration_ms=opp.duration_ms,
                    detection_count=opp.detection_count, is_expired=opp.is_expired,
                )
                total += 1

            for trade in request.trades:
                self.brain.train_on_trade_result(
                    opportunity_key=trade.opportunity_key, chain=trade.chain,
                    opp_type=trade.type, tokens=list(trade.tokens),
                    dexes=list(trade.dexes), success=trade.success,
                    expected_profit_usd=safe_float(trade.expected_profit_usd),
                    actual_profit_usd=safe_float(trade.actual_profit_usd),
                    expected_slippage=safe_float(trade.expected_slippage),
                    actual_slippage=safe_float(trade.actual_slippage),
                    gas_used=safe_float(trade.gas_used),
                    gas_price_gwei=safe_float(trade.gas_price_gwei),
                    execution_time_ms=trade.execution_time_ms,
                    failure_reason=trade.failure_reason,
                    timestamp_ms=trade.timestamp_ms,
                )
                total += 1

            for sim in request.simulations:
                self.brain.train_on_simulation(
                    opportunity_key=sim.opportunity_key, chain=sim.chain,
                    tokens=list(sim.tokens), dexes=list(sim.dexes),
                    would_succeed=sim.would_succeed,
                    simulated_profit_usd=safe_float(sim.simulated_profit_usd),
                    simulated_slippage=safe_float(sim.simulated_slippage),
                    simulated_gas=safe_float(sim.simulated_gas),
                    error_message=sim.error_message,
                    timestamp_ms=sim.timestamp_ms,
                )
                total += 1

            return brain_pb2.TrainResponse(
                accepted=True, total_trained=total,
                message=f"Batch: {total} samples processed",
            )
        except Exception as e:
            logger.error(f"TrainBatch error: {e}")
            return brain_pb2.TrainResponse(accepted=False, message=str(e))


    def EvaluateOpportunity(self, request, context):
        try:
            result = self.brain.evaluate_opportunity(
                key=request.key, chain=request.chain, opp_type=request.type,
                tokens=list(request.tokens), dexes=list(request.dexes),
                spread_pct=safe_float(request.spread_pct),
                estimated_profit_usd=safe_float(request.estimated_profit_usd),
                liquidity_usd=safe_float(request.liquidity_usd),
                gas_price_gwei=safe_float(request.gas_price_gwei),
                hour_utc=request.hour_utc,
                detection_count=request.detection_count,
                duration_ms=request.duration_ms,
            )

            factors = []
            for f in result.get("factors", []):
                factors.append(brain_pb2.Factor(
                    name=f["name"], value=f["value"],
                    weight=f["weight"], contribution=f["contribution"],
                ))

            return brain_pb2.EvaluateResponse(
                should_execute=result["should_execute"],
                confidence=result["confidence"],
                predicted_profit_usd=result["predicted_profit_usd"],
                risk_score=result["risk_score"],
                phantom_score=result["phantom_score"],
                chain_quality=result["chain_quality"],
                timing_score=result["timing_score"],
                reason=result["reason"],
                factors=factors,
            )
        except Exception as e:
            logger.error(f"EvaluateOpportunity error: {e}")
            return brain_pb2.EvaluateResponse(
                should_execute=False, reason=f"Brain error: {e}",
            )

    def PredictProfit(self, request, context):
        try:
            result = self.brain.profit_predictor.predict_profit(
                chain=request.chain, opp_type=request.type,
                spread_pct=safe_float(request.spread_pct),
                estimated_profit_usd=0.0,
                liquidity_usd=safe_float(request.liquidity_usd),
                gas_price_gwei=safe_float(request.gas_price_gwei),
                hour_utc=request.hour_utc,
            )
            return brain_pb2.ProfitResponse(
                predicted_profit_usd=str(result["predicted_profit_usd"]),
                confidence=str(result["confidence"]),
                min_profit=str(result["min_profit_usd"]),
                max_profit=str(result["max_profit_usd"]),
            )
        except Exception as e:
            logger.error(f"PredictProfit error: {e}")
            return brain_pb2.ProfitResponse(confidence="0")

    def IsPhantom(self, request, context):
        try:
            is_ph, prob, reason = self.brain.phantom_detector.is_phantom(
                chain=request.chain, opp_type="two_leg",
                spread_pct=safe_float(request.spread_pct),
                estimated_profit_usd=0.0,
                liquidity_usd=safe_float(request.liquidity_usd),
                gas_price_gwei=0.0, hour_utc=0,
                detection_count=request.detection_count,
                duration_ms=request.duration_ms,
            )
            return brain_pb2.PhantomCheckResponse(
                is_phantom=is_ph,
                phantom_probability=str(prob),
                reason=reason,
            )
        except Exception as e:
            logger.error(f"IsPhantom error: {e}")
            return brain_pb2.PhantomCheckResponse(is_phantom=False)

    def AssessRisk(self, request, context):
        try:
            safety_scores = [ts.safety_score for ts in request.token_safety]
            has_honeypot = any(ts.is_honeypot for ts in request.token_safety)
            buy_tax = max((safe_float(ts.buy_tax) for ts in request.token_safety), default=0.0)
            sell_tax = max((safe_float(ts.sell_tax) for ts in request.token_safety), default=0.0)

            result = self.brain.risk_assessor.assess_risk(
                chain=request.chain, opp_type=request.type,
                amount_usd=safe_float(request.amount_usd),
                spread_pct=safe_float(request.spread_pct),
                liquidity_usd=safe_float(request.liquidity_usd),
                gas_price_gwei=safe_float(request.gas_price_gwei),
                safety_scores=safety_scores if safety_scores else None,
                has_honeypot=has_honeypot,
                buy_tax=buy_tax, sell_tax=sell_tax,
            )
            return brain_pb2.RiskResponse(
                risk_score=str(result["risk_score"]),
                risk_level=result["risk_level"],
                warnings=result["warnings"],
                max_safe_amount_usd=str(result["max_safe_amount_usd"]),
            )
        except Exception as e:
            logger.error(f"AssessRisk error: {e}")
            return brain_pb2.RiskResponse(risk_score="1.0", risk_level="critical")

    def GetBestTradingWindow(self, request, context):
        try:
            chain = request.chain or "arbitrum"
            window = self.brain.timing_model.get_best_window(chain)

            hours = []
            for h in window["hours"]:
                hours.append(brain_pb2.HourScore(
                    hour_utc=h["hour_utc"],
                    quality=str(h["quality"]),
                ))

            return brain_pb2.TradingWindowResponse(
                hours=hours,
                best_hour_utc=window["best_hour"],
                worst_hour_utc=window["worst_hour"],
                current_quality=str(window["hours"][int(time.time() / 3600) % 24]["quality"]),
            )
        except Exception as e:
            logger.error(f"GetBestTradingWindow error: {e}")
            return brain_pb2.TradingWindowResponse()

    # FLASH LOAN SIZING

    def CalculateFlashAmount(self, request, context):
        try:
            chain = request.chain
            opp_type = request.type or "two_leg"
            spread_pct = safe_float(request.spread_pct)
            liquidity_usd = safe_float(request.liquidity_usd)
            estimated_profit_usd = safe_float(request.estimated_profit_usd)
            gas_price_gwei = safe_float(request.gas_price_gwei)
            tokens = list(request.tokens)
            dexes = list(request.dexes)
            pool_reserve_usd = safe_float(request.pool_reserve_usd)
            max_flash_usd = safe_float(request.max_flash_usd)
            min_flash_usd = safe_float(request.min_flash_usd)

            reasoning_parts = []
            models_used = 0
            models_trained = 0

            # 1. Risk assessment via ML model
            risk_score = 0.5  # fallback heuristic
            risk_from_model = False
            try:
                if self.brain.risk_assessor._train_count > 0:
                    risk_result = self.brain.risk_assessor.assess_risk(
                        chain=chain,
                        opp_type=opp_type,
                        amount_usd=estimated_profit_usd * 10.0,
                        spread_pct=spread_pct,
                        liquidity_usd=liquidity_usd,
                        gas_price_gwei=gas_price_gwei,
                    )
                    risk_score = risk_result["risk_score"]
                    risk_from_model = True
                    models_used += 1
                    models_trained += 1
                    reasoning_parts.append(
                        f"Risk model: score={risk_score:.3f}, level={risk_result['risk_level']}"
                    )
                else:
                    # Heuristic risk: high gas + low liquidity = high risk
                    if liquidity_usd > 0 and gas_price_gwei > 0:
                        gas_cost_est = gas_price_gwei * 300000 * 1e-9 * 2000.0  # rough ETH price
                        gas_to_profit = gas_cost_est / max(estimated_profit_usd, 0.01)
                        risk_score = min(1.0, 0.3 + gas_to_profit * 0.5)
                    reasoning_parts.append(
                        f"Risk heuristic (model untrained): score={risk_score:.3f}"
                    )
                    models_used += 1
            except Exception as e:
                reasoning_parts.append(f"Risk assessment failed: {e}")

            # 2. Profit prediction via ML model
            predicted_profit = estimated_profit_usd  # fallback
            profit_confidence = 0.3
            profit_from_model = False
            try:
                if self.brain.profit_predictor._train_count > 0:
                    profit_pred = self.brain.profit_predictor.predict_profit(
                        chain=chain,
                        opp_type=opp_type,
                        spread_pct=spread_pct,
                        estimated_profit_usd=estimated_profit_usd,
                        liquidity_usd=liquidity_usd,
                        gas_price_gwei=gas_price_gwei,
                        hour_utc=int(time.time() / 3600) % 24,
                        tokens=tokens,
                        dexes=dexes,
                    )
                    predicted_profit = profit_pred["predicted_profit_usd"]
                    profit_confidence = profit_pred["confidence"]
                    profit_from_model = True
                    models_trained += 1
                    reasoning_parts.append(
                        f"Profit model: predicted=${predicted_profit:.2f}, confidence={profit_confidence:.3f}"
                    )
                else:
                    reasoning_parts.append(
                        f"Profit heuristic (model untrained): est=${estimated_profit_usd:.2f}"
                    )
                models_used += 1
            except Exception as e:
                reasoning_parts.append(f"Profit prediction failed: {e}")

            # 3. Pool health & bot competition (V2 models)
            pool_health_score = 0.5  # neutral default
            bot_competition_score = 0.0  # assume no bots
            try:
                if (
                    hasattr(self.brain, "pool_health_model")
                    and self.brain.pool_health_model is not None
                    and hasattr(self.brain.pool_health_model, "buffer")
                    and self.brain.pool_health_model.buffer.size > 0
                    and hasattr(self.brain.pool_health_model, "predict_health")
                ):
                    ph_feats = np.zeros(
                        self.brain.pool_health_model.input_dim, dtype=np.float32
                    )
                    ph_feats[0] = min(spread_pct / 50.0, 1.0)
                    ph_feats[1] = np.log1p(liquidity_usd) / 25.0
                    ph_feats[2] = np.log1p(pool_reserve_usd) / 25.0
                    ph_feats[3] = min(gas_price_gwei / 200.0, 1.0)
                    ph_feats[4] = float(hash(chain) % 100) / 100.0
                    ph_feats[5] = float(int(time.time() / 3600) % 24) / 24.0
                    health, category, _ = self.brain.pool_health_model.predict_health(
                        ph_feats
                    )
                    pool_health_score = health
                    models_trained += 1
                    reasoning_parts.append(
                        f"Pool health model: score={health:.3f}, category={category}"
                    )
                else:
                    reasoning_parts.append("Pool health: no trained model, using neutral 0.5")
                models_used += 1
            except Exception as e:
                reasoning_parts.append(f"Pool health check failed: {e}")

            try:
                if (
                    hasattr(self.brain, "bot_detector")
                    and self.brain.bot_detector is not None
                    and hasattr(self.brain.bot_detector, "buffer")
                    and self.brain.bot_detector.buffer.size > 0
                    and hasattr(self.brain.bot_detector, "predict_bot_probability")
                ):
                    # Build 12-dim features for bot detection
                    bot_feats = np.zeros(12, dtype=np.float32)
                    bot_feats[0] = min(spread_pct / 10.0, 1.0)
                    bot_feats[1] = np.log1p(liquidity_usd) / 25.0
                    bot_feats[2] = min(gas_price_gwei / 200.0, 1.0)
                    bot_feats[3] = float(hash(chain) % 100) / 100.0
                    bot_feats[4] = np.log1p(estimated_profit_usd) / 10.0
                    bot_feats[5] = np.log1p(pool_reserve_usd) / 25.0
                    bot_competition_score = self.brain.bot_detector.predict_bot_probability(
                        bot_feats
                    )
                    models_trained += 1
                    reasoning_parts.append(
                        f"Bot detector: competition={bot_competition_score:.3f}"
                    )
                else:
                    reasoning_parts.append("Bot detector: no trained model, assuming no bots")
                models_used += 1
            except Exception as e:
                reasoning_parts.append(f"Bot detection failed: {e}")

            # 4. Calculate optimal flash loan size
            effective_liquidity = pool_reserve_usd if pool_reserve_usd > 0 else liquidity_usd
            if effective_liquidity <= 0:
                logger.warning(
                    "CalculateFlashAmount: zero liquidity for chain=%s tokens=%s",
                    chain, tokens,
                )
                return brain_pb2.FlashAmountResponse(
                    recommended_flash_usd="0",
                    confidence="0",
                    fraction_pct="0",
                    risk_score=str(risk_score),
                    reasoning="Cannot calculate: zero pool liquidity",
                    use_flash_loan=False,
                )

            # Base fraction: 2% of effective liquidity
            fraction_pct = 2.0
            reasoning_parts.append(f"Base fraction: {fraction_pct:.1f}% of liquidity")

            # Adjust UP for high spread (opportunity is large)
            if spread_pct > 5.0:
                fraction_pct += 2.0
                reasoning_parts.append(
                    f"Spread {spread_pct:.2f}% > 5%: +2% fraction (very high spread)"
                )
            elif spread_pct > 2.0:
                fraction_pct += 1.0
                reasoning_parts.append(
                    f"Spread {spread_pct:.2f}% > 2%: +1% fraction (high spread)"
                )

            # Adjust DOWN for high risk
            if risk_score > 0.7:
                fraction_pct -= 1.0
                reasoning_parts.append(
                    f"Risk {risk_score:.3f} > 0.7: -1% fraction (high risk)"
                )
            elif risk_score > 0.5:
                fraction_pct -= 0.5
                reasoning_parts.append(
                    f"Risk {risk_score:.3f} > 0.5: -0.5% fraction (moderate risk)"
                )

            # Adjust DOWN for high gas relative to profit
            if predicted_profit > 0:
                gas_cost_est = gas_price_gwei * 300000 * 1e-9 * 2000.0  # rough gas cost in USD
                gas_to_profit_ratio = gas_cost_est / predicted_profit
                if gas_to_profit_ratio > 0.5:
                    fraction_pct -= 1.0
                    reasoning_parts.append(
                        f"Gas/profit ratio {gas_to_profit_ratio:.2f} > 0.5: -1% fraction"
                    )
                elif gas_to_profit_ratio > 0.3:
                    fraction_pct -= 0.5
                    reasoning_parts.append(
                        f"Gas/profit ratio {gas_to_profit_ratio:.2f} > 0.3: -0.5% fraction"
                    )

            # Adjust DOWN for bot competition
            if bot_competition_score > 0.7:
                fraction_pct -= 1.0
                reasoning_parts.append(
                    f"Bot competition {bot_competition_score:.3f} > 0.7: -1% fraction (high competition)"
                )
            elif bot_competition_score > 0.4:
                fraction_pct -= 0.5
                reasoning_parts.append(
                    f"Bot competition {bot_competition_score:.3f} > 0.4: -0.5% fraction"
                )

            # Adjust DOWN for unhealthy pool
            if pool_health_score < 0.3:
                fraction_pct -= 0.5
                reasoning_parts.append(
                    f"Pool health {pool_health_score:.3f} < 0.3: -0.5% fraction (unhealthy pool)"
                )

            # Clamp fraction to at least 0.1%
            fraction_pct = max(0.1, fraction_pct)

            # Calculate raw flash amount
            flash_amount = effective_liquidity * fraction_pct / 100.0

            # Price impact guard: never borrow more than 5% of pool liquidity
            max_by_impact = effective_liquidity * 0.05
            if flash_amount > max_by_impact:
                flash_amount = max_by_impact
                fraction_pct = 5.0
                reasoning_parts.append(
                    f"Capped at 5% of pool liquidity (${max_by_impact:.2f}) for price impact guard"
                )

            # Clamp to min/max from config
            if max_flash_usd > 0 and flash_amount > max_flash_usd:
                flash_amount = max_flash_usd
                fraction_pct = (flash_amount / effective_liquidity) * 100.0
                reasoning_parts.append(
                    f"Capped at max_flash_usd=${max_flash_usd:.2f}"
                )

            if min_flash_usd > 0 and flash_amount < min_flash_usd:
                flash_amount = min_flash_usd
                fraction_pct = (flash_amount / effective_liquidity) * 100.0
                reasoning_parts.append(
                    f"Raised to min_flash_usd=${min_flash_usd:.2f}"
                )

            # 5. Determine whether flash loan is worthwhile
            # Flash loan makes sense if: profit > flash_loan_fee + gas
            # Typical flash loan fee: 0% (Balancer), 0.09% (Aave), 0.3% (UniV2)
            best_fee_pct = 0.0  # Balancer is free
            flash_fee_usd = flash_amount * best_fee_pct / 100.0
            gas_cost_usd = gas_price_gwei * 300000 * 1e-9 * 2000.0  # rough estimate
            net_after_fees = predicted_profit - flash_fee_usd - gas_cost_usd
            use_flash = net_after_fees > 0 and flash_amount > 0

            if not use_flash:
                reasoning_parts.append(
                    f"Flash loan NOT recommended: net_after_fees=${net_after_fees:.2f} "
                    f"(profit=${predicted_profit:.2f}, flash_fee=${flash_fee_usd:.2f}, gas=${gas_cost_usd:.2f})"
                )
            else:
                reasoning_parts.append(
                    f"Flash loan recommended: net_after_fees=${net_after_fees:.2f}"
                )

            # 6. Confidence calculation
            # High confidence if models are trained, low if heuristic-only
            if models_trained >= 3:
                confidence = 0.85
                if profit_from_model:
                    confidence = min(0.95, confidence + profit_confidence * 0.1)
                reasoning_parts.append(
                    f"Confidence: HIGH ({models_trained}/{models_used} models trained)"
                )
            elif models_trained >= 1:
                confidence = 0.55 + models_trained * 0.1
                reasoning_parts.append(
                    f"Confidence: MEDIUM ({models_trained}/{models_used} models trained)"
                )
            else:
                confidence = 0.3
                reasoning_parts.append(
                    f"Confidence: LOW (heuristic-only, 0/{models_used} models trained)"
                )

            reasoning = "; ".join(reasoning_parts)

            logger.info(
                "CalculateFlashAmount: chain=%s, flash=$%.2f, fraction=%.2f%%, "
                "risk=%.3f, confidence=%.3f, use_flash=%s",
                chain, flash_amount, fraction_pct, risk_score, confidence, use_flash,
            )

            return brain_pb2.FlashAmountResponse(
                recommended_flash_usd=f"{flash_amount:.2f}",
                confidence=f"{confidence:.4f}",
                fraction_pct=f"{fraction_pct:.4f}",
                risk_score=f"{risk_score:.4f}",
                reasoning=reasoning,
                use_flash_loan=use_flash,
            )

        except Exception as e:
            logger.error("CalculateFlashAmount error: %s", e)
            return brain_pb2.FlashAmountResponse(
                recommended_flash_usd="0",
                confidence="0",
                fraction_pct="0",
                risk_score="1.0",
                reasoning=f"Error calculating flash amount: {e}",
                use_flash_loan=False,
            )


    def GetChainRanking(self, request, context):
        try:
            ranking = self.brain.get_chain_ranking()
            chains = []
            for r in ranking:
                chains.append(brain_pb2.ChainStats(
                    chain=r["chain"],
                    total_opportunities=r["total_opportunities"],
                    real_opportunities=r["real_opportunities"],
                    phantom_opportunities=r["phantom_opportunities"],
                    total_trades=r["total_trades"],
                    successful_trades=r["successful_trades"],
                    total_profit_usd=str(r["total_profit_usd"]),
                    avg_spread_pct=str(r["avg_spread_pct"]),
                    avg_duration_sec=str(r["avg_duration_sec"]),
                    success_rate=str(r["success_rate"]),
                    quality_score=str(r["quality_score"]),
                    is_enabled=r["is_enabled"],
                    disabled_reason=r.get("disabled_reason", ""),
                ))
            return brain_pb2.ChainRankingResponse(chains=chains)
        except Exception as e:
            logger.error(f"GetChainRanking error: {e}")
            return brain_pb2.ChainRankingResponse()

    def GetPhantomList(self, request, context):
        try:
            limit = request.limit if request.limit > 0 else 50
            phantoms = self.brain.phantom_tracker.get_phantom_list(limit=limit)
            entries = []
            for p in phantoms:
                entries.append(brain_pb2.PhantomEntry(
                    key=p.get("key", ""),
                    chain=p.get("chain", ""),
                    tokens=p.get("tokens", ""),
                    dexes=p.get("dexes", ""),
                    avg_spread_pct=str(p.get("avg_spread_pct", 0.0)),
                    detection_count=int(p.get("detection_count", 0)),
                    duration_sec=str(p.get("duration_sec", 0.0)),
                    reason=p.get("reason", ""),
                    first_seen_ms=int(p.get("first_seen_ms", 0)),
                    last_seen_ms=int(p.get("last_seen_ms", 0)),
                ))
            return brain_pb2.PhantomListResponse(phantoms=entries)
        except Exception as e:
            logger.error(f"GetPhantomList error: {e}")
            return brain_pb2.PhantomListResponse()

    def GetRecommendations(self, request, context):
        try:
            recs = self.brain.get_recommendations()
            result = []
            for r in recs:
                result.append(brain_pb2.Recommendation(
                    type=r["type"],
                    target=r["target"],
                    reason=r["reason"],
                    confidence=r["confidence"],
                    impact=r["impact"],
                ))
            return brain_pb2.RecommendationsResponse(recommendations=result)
        except Exception as e:
            logger.error(f"GetRecommendations error: {e}")
            return brain_pb2.RecommendationsResponse()

    def GetModelStats(self, request, context):
        try:
            stats = self.brain.get_model_stats()
            models = []
            for m in stats["models"]:
                models.append(brain_pb2.ModelInfo(
                    name=m["name"],
                    type=m["type"],
                    parameters=m["parameters"],
                    accuracy=str(m.get("accuracy", 0)),
                    loss=str(m.get("last_loss", 0)),
                    train_count=m["train_count"],
                    predict_count=m["predict_count"],
                    last_trained=str(m.get("last_trained", 0)),
                ))
            return brain_pb2.ModelStatsResponse(
                total_training_samples=stats["total_training_samples"],
                total_predictions=stats["total_predictions"],
                uptime_sec=str(stats["uptime_sec"]),
                replay_buffer_size=stats["replay_buffer_size"],
                replay_buffer_capacity=stats["replay_buffer_capacity"],
                models=models,
                cpu_usage_pct=str(stats["cpu_usage_pct"]),
                memory_mb=str(stats["memory_mb"]),
                last_train_ms=int(stats["last_train_ms"]),
                avg_prediction_ms=str(stats["avg_prediction_ms"]),
            )
        except Exception as e:
            logger.error(f"GetModelStats error: {e}")
            return brain_pb2.ModelStatsResponse()


    def HealthCheck(self, request, context):
        return brain_pb2.HealthResponse(
            healthy=True,
            version=self.brain.config.version,
            uptime=str(time.time() - self.brain._started_at),
            models_loaded=len(self.brain._models),
            status=self.brain._status,
        )

    def SaveModels(self, request, context):
        try:
            size = self.brain._save_all_models()
            return brain_pb2.SaveResponse(
                success=True,
                message="All models saved",
                size_bytes=size,
            )
        except Exception as e:
            return brain_pb2.SaveResponse(success=False, message=str(e))

    def LoadModels(self, request, context):
        try:
            loaded = self.brain._load_all_models()
            return brain_pb2.LoadResponse(
                success=True,
                message=f"Loaded {loaded} models",
                models_loaded=loaded,
            )
        except Exception as e:
            return brain_pb2.LoadResponse(success=False, message=str(e))

    # V2: DATA FEED & ADVANCED QUERIES

    def FeedSwapData(self, request, context):
        try:
            swaps = []
            for s in request.swaps:
                swaps.append({
                    "chain": s.chain, "pool_address": s.pool_address,
                    "dex": s.dex, "token_a": s.token_a, "token_b": s.token_b,
                    "amount_a": safe_float(s.amount_a), "amount_b": safe_float(s.amount_b),
                    "reserve_a": safe_float(s.reserve_a), "reserve_b": safe_float(s.reserve_b),
                    "price": safe_float(s.price), "sender": s.sender,
                    "tx_hash": s.tx_hash, "block_number": s.block_number,
                    "timestamp_ms": s.timestamp_ms,
                    "gas_price_gwei": safe_float(s.gas_price_gwei),
                    "gas_used": safe_float(s.gas_used),
                    "spread_bps": safe_float(s.spread_bps),
                    "pair": s.pair,
                    "amount_in_usd": safe_float(getattr(s, "amount_in_usd", 0)),
                    "native_token_price_usd": safe_float(getattr(s, "native_token_price_usd", 0)),
                })
            result = self.brain.feed_swap_data(swaps)
            return brain_pb2.FeedSwapResponse(
                processed=result.get("processed", 0),
                feature_store_size=result.get("feature_store_size", 0),
            )
        except Exception as e:
            logger.error("FeedSwapData error: %s", e)
            return brain_pb2.FeedSwapResponse(message=str(e))

    def EvaluateOpportunityV2(self, request, context):
        try:
            result = self.brain.evaluate_opportunity_v2(
                key=request.key, chain=request.chain, opp_type=request.type,
                tokens=list(request.tokens), dexes=list(request.dexes),
                spread_pct=safe_float(request.spread_pct),
                estimated_profit_usd=safe_float(request.estimated_profit_usd),
                liquidity_usd=safe_float(request.liquidity_usd),
                gas_price_gwei=safe_float(request.gas_price_gwei),
                hour_utc=request.hour_utc,
                detection_count=request.detection_count,
                duration_ms=request.duration_ms,
            )
            factors = [
                brain_pb2.Factor(
                    name=f["name"], value=f["value"],
                    weight=f["weight"], contribution=f["contribution"],
                )
                for f in result.get("factors", [])
            ]
            return brain_pb2.EvaluateV2Response(
                should_execute=result.get("should_execute", False),
                confidence=str(result.get("confidence", "0")),
                predicted_profit_usd=str(result.get("predicted_profit_usd", "0")),
                risk_score=str(result.get("risk_score", "1")),
                phantom_score=str(result.get("phantom_score", "0")),
                chain_quality=str(result.get("chain_quality", "0")),
                timing_score=str(result.get("timing_score", "0")),
                reason=result.get("reason", ""),
                factors=factors,
                signal_quality=str(result.get("signal_quality", "0")),
                pool_health_score=str(result.get("pool_health_score", "0")),
                bot_competition=str(result.get("bot_competition", "0")),
                slippage_predicted_bps=str(result.get("slippage_predicted_bps", "0")),
                fee_optimized_gwei=str(result.get("fee_optimized_gwei", "0")),
                net_profit_usd=str(result.get("net_profit_usd", "0")),
                pipeline_steps_passed=result.get("pipeline_steps_passed", 0),
                pipeline_steps_total=result.get("pipeline_steps_total", 10),
            )
        except Exception as e:
            logger.error("EvaluateOpportunityV2 error: %s", e)
            return brain_pb2.EvaluateV2Response(should_execute=False, reason=str(e))

    def GetPoolHealth(self, request, context):
        try:
            if hasattr(self.brain, "get_pool_health"):
                result = self.brain.get_pool_health(
                    chain=request.chain,
                    pool_address=request.pool_address,
                )
            else:
                result = {}
            return brain_pb2.PoolHealthResponse(
                health_score=str(result.get("health_score", "0")),
                category=result.get("category", "unknown"),
                warnings=result.get("warnings", []),
                swap_count_1h=result.get("swap_count_1h", 0),
                volume_1h_usd=str(result.get("volume_1h_usd", "0")),
                unique_traders_1h=result.get("unique_traders_1h", 0),
                bot_ratio=str(result.get("bot_ratio", "0")),
            )
        except Exception as e:
            logger.error("GetPoolHealth error: %s", e)
            return brain_pb2.PoolHealthResponse(
                health_score="0", category="error",
            )

    def GetFeeOptimization(self, request, context):
        try:
            if hasattr(self.brain, "get_fee_optimization"):
                result = self.brain.get_fee_optimization(
                    chain=request.chain,
                    base_fee_gwei=safe_float(request.base_fee_gwei),
                    congestion_level=safe_float(request.congestion_level),
                    gross_profit_usd=safe_float(request.gross_profit_usd),
                )
            else:
                result = {}
            return brain_pb2.FeeOptResponse(
                optimal_fee_gwei=str(result.get("optimal_fee_gwei", "0")),
                fee_multiplier=str(result.get("fee_multiplier", "1.0")),
                estimated_gas_cost_usd=str(result.get("estimated_gas_cost_usd", "0")),
                net_profit_usd=str(result.get("net_profit_usd", "0")),
                is_profitable=result.get("is_profitable", False),
            )
        except Exception as e:
            logger.error("GetFeeOptimization error: %s", e)
            return brain_pb2.FeeOptResponse(is_profitable=False)

    def GetCognitionStats(self, request, context):
        try:
            v2 = self.brain.get_v2_stats()
            hyp = v2.get("hypotheses", {})
            wi = v2.get("what_if", {})
            return brain_pb2.CognitionStatsResponse(
                active_hypotheses=hyp.get("active_count", 0),
                confirmed_hypotheses=hyp.get("confirmed_count", 0),
                rejected_hypotheses=hyp.get("rejected_count", 0),
                opinions_count=v2.get("opinions_count", 0),
                total_missed_profit_usd=str(wi.get("total_missed_profit", 0)),
                worst_miss_usd=str(wi.get("worst_miss", 0)),
                what_if_queue_size=wi.get("queue_size", 0),
                curiosity_tasks_active=0,
                meta_learner_status="active" if v2.get("meta_learner") else "inactive",
            )
        except Exception as e:
            logger.error("GetCognitionStats error: %s", e)
            return brain_pb2.CognitionStatsResponse()

    def GetV2Stats(self, request, context):
        try:
            v2 = self.brain.get_v2_stats()
            try:
                import psutil
                mem_mb = psutil.Process().memory_info().rss / 1024 / 1024
            except ImportError:
                mem_mb = 0.0

            cognition = brain_pb2.CognitionStatsResponse(
                active_hypotheses=v2.get("hypotheses", {}).get("active_count", 0),
                confirmed_hypotheses=v2.get("hypotheses", {}).get("confirmed_count", 0),
                rejected_hypotheses=v2.get("hypotheses", {}).get("rejected_count", 0),
                opinions_count=v2.get("opinions_count", 0),
            )

            return brain_pb2.V2StatsResponse(
                feature_store_size=v2.get("feature_store_size", 0),
                pools_tracked=v2.get("pools_tracked", 0),
                v2_models_count=v2.get("v2_models_count", 0),
                total_models=v2.get("total_models", 0),
                memory_usage_mb=f"{mem_mb:.1f}",
                cognition=cognition,
            )
        except Exception as e:
            logger.error("GetV2Stats error: %s", e)
            return brain_pb2.V2StatsResponse()


def serve():
    logging.basicConfig(
        level=logging.INFO,
        format="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
        handlers=[
            logging.StreamHandler(),
            logging.FileHandler("logs/brain_ml.log", mode="a"),
        ],
    )

    config = BrainConfig.from_env()

    logger.info("=" * 60)
    logger.info("NEUROARB Brain ML V2 v%s", config.version)
    logger.info("Threads: %d, Buffer: %d", config.max_threads, config.max_replay_buffer)
    logger.info("=" * 60)

    # Phase 0: Bootstrap from project
    world = None
    project_root = os.environ.get(
        "PROJECT_ROOT",
        os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
    )
    try:
        from brain_ml.bootstrap import ProjectScanner, WorldModel
        scanner = ProjectScanner(project_root)
        scan_result = scanner.scan()
        world = WorldModel.build_from_scan(scan_result)
        logger.info(world.summary())
    except ImportError:
        logger.warning("Bootstrap module not available, starting without world model")
    except Exception as e:
        logger.warning("Bootstrap failed (non-fatal): %s", e)

    # Phase 0b: Test endpoints (optional)
    if world:
        try:
            import asyncio
            from brain_ml.bootstrap import EndpointTester
            tester = EndpointTester()
            results = asyncio.run(tester.test_all(world))
            active = sum(1 for r in results if r.status == "active")
            logger.info("Endpoint testing: %d/%d active", active, len(results))
        except ImportError:
            logger.info("Skipping endpoint testing (missing async deps)")
        except Exception as e:
            logger.warning("Endpoint testing failed (non-fatal): %s", e)

    brain = BrainCore(config, world_model=world)
    brain.start()

    server = grpc.server(
        futures.ThreadPoolExecutor(max_workers=8),
        options=[
            ("grpc.max_send_message_length", 10 * 1024 * 1024),
            ("grpc.max_receive_message_length", 10 * 1024 * 1024),
        ],
    )
    brain_pb2_grpc.add_BrainMLServicer_to_server(BrainMLServicer(brain), server)

    # Unix socket (primary) + TCP (fallback)
    socket_path = config.grpc_socket
    if os.path.exists(socket_path):
        os.unlink(socket_path)

    server.add_insecure_port(f"unix:{socket_path}")
    server.add_insecure_port(f"[::]:{config.grpc_port}")

    server.start()
    logger.info(f"gRPC server listening on unix:{socket_path} and port {config.grpc_port}")

    # Graceful shutdown
    def handle_signal(signum, frame):
        logger.info(f"Received signal {signum}, shutting down...")
        brain.stop()
        server.stop(grace=5)

    signal.signal(signal.SIGTERM, handle_signal)
    signal.signal(signal.SIGINT, handle_signal)

    try:
        server.wait_for_termination()
    except KeyboardInterrupt:
        brain.stop()
        server.stop(grace=5)

    logger.info("Brain ML server terminated")


if __name__ == "__main__":
    serve()
