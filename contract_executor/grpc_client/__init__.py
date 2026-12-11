"""
NEUROARB Contract Executor -- gRPC Client

Provides BrainGrpcClient for communicating with the brain_ml gRPC server.
The brain_ml server runs on unix:///tmp/neuroarb_brain.sock (primary)
or tcp localhost:50051 (fallback).

Circuit breaker: 5 consecutive failures -> 10 second cooldown.
Timeout per RPC: 5 seconds.
"""

from contract_executor.grpc_client.brain_client import BrainGrpcClient

__all__ = [
    "BrainGrpcClient",
]
