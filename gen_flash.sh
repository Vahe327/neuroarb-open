#!/bin/sh
export PATH="${HOME}/go/bin:${PATH}"
cd "$(dirname "$0")"
protoc --go_out=. --go_opt=module=neuroarb -I internal/brain/brainpb internal/brain/brainpb/flash_amount.proto
echo "done: $?"
