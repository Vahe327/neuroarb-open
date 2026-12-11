#!/bin/bash
export PATH="${HOME}/go/bin:${PATH}"
cd "$(dirname "$0")"
protoc \
  --go_out=. \
  --go_opt=module=neuroarb \
  --go-grpc_out=. \
  --go-grpc_opt=module=neuroarb \
  -I brain_ml/proto \
  brain_ml/proto/brain.proto
echo "EXIT_CODE=$?"
