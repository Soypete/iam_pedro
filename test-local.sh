#!/bin/bash

# Simple test script to run Pedro bots locally with Docker
# Usage: ./test-local.sh [discord|twitch]

set -e

SERVICE=${1:-"discord"}

echo "=== Testing Pedro $SERVICE Bot Locally ==="
echo ""

# Check for required environment variables
if [ -z "$MODEL" ]; then
    echo "ERROR: MODEL environment variable not set"
    echo "Example: export MODEL='hugging-quants/Meta-Llama-3.1-8B-Instruct-AWQ-INT4'"
    exit 1
fi

if [ -z "$LLAMA_CPP_PATH" ]; then
    echo "ERROR: LLAMA_CPP_PATH environment variable not set"
    echo "Example: export LLAMA_CPP_PATH='http://100.93.195.29:8000'"
    exit 1
fi

# The Twitch bot takes its chat model from Kei through kei-proxy and exits at
# startup without it, so check before building anything.
if [ "$SERVICE" = "twitch" ]; then
    if [ -z "$KEI_RUNTIME_SOCKET_PATH" ]; then
        echo "ERROR: KEI_RUNTIME_SOCKET_PATH environment variable not set"
        echo "Start kei-proxy, then export the absolute path of its runtime socket"
        echo "Example: export KEI_RUNTIME_SOCKET_PATH='/run/kei-proxy/runtime.sock'"
        exit 1
    fi

    # ${VAR:+set} keeps the token itself out of 'bash -x' output.
    if [ -z "${KEI_RUNTIME_TOKEN:+set}" ]; then
        echo "ERROR: KEI_RUNTIME_TOKEN environment variable not set"
        echo "Export it from your secret manager; do not write it to a file"
        exit 1
    fi

    if [[ "$KEI_RUNTIME_SOCKET_PATH" != /* ]] || [ ! -S "$KEI_RUNTIME_SOCKET_PATH" ]; then
        echo "ERROR: KEI_RUNTIME_SOCKET_PATH is not the absolute path of a socket: $KEI_RUNTIME_SOCKET_PATH"
        echo "Is kei-proxy running?"
        exit 1
    fi
fi

# Stop existing container if running
docker stop pedro-$SERVICE-test 2>/dev/null || true
docker rm pedro-$SERVICE-test 2>/dev/null || true

# Build the image
echo "Building $SERVICE container..."
docker build -f cli/$SERVICE/${SERVICE}Bot.Dockerfile -t pedro-$SERVICE-test .

# Run based on service type
if [ "$SERVICE" = "discord" ]; then
    if [ -z "$DISCORD_TOKEN" ]; then
        echo "ERROR: DISCORD_TOKEN environment variable not set"
        exit 1
    fi

    if [ -z "$POSTGRES_URL" ]; then
        echo "ERROR: POSTGRES_URL environment variable not set"
        exit 1
    fi

    echo "Starting Discord bot..."
    docker run --rm -it \
        --name pedro-discord-test \
        -p 6060:6060 \
        -e DISCORD_TOKEN="$DISCORD_TOKEN" \
        -e POSTGRES_URL="$POSTGRES_URL" \
        -e POSTGRES_VECTOR_URL="${POSTGRES_VECTOR_URL:-}" \
        -e LLAMA_CPP_PATH="$LLAMA_CPP_PATH" \
        -e MODEL="$MODEL" \
        -e OPENAI_API_KEY="test" \
        pedro-discord-test -errorLevel debug

elif [ "$SERVICE" = "twitch" ]; then
    if [ -z "$TWITCH_ID" ]; then
        echo "ERROR: TWITCH_ID environment variable not set"
        exit 1
    fi

    if [ -z "$TWITCH_SECRET" ]; then
        echo "ERROR: TWITCH_SECRET environment variable not set"
        exit 1
    fi

    if [ -z "$POSTGRES_URL" ]; then
        echo "ERROR: POSTGRES_URL environment variable not set"
        exit 1
    fi

    # The socket is mounted at its host path, so the same
    # KEI_RUNTIME_SOCKET_PATH is right in the container. '-e NAME' without a
    # value keeps the token off the docker command line.
    echo "Starting Twitch bot..."
    docker run --rm -it \
        --name pedro-twitch-test \
        -p 6061:6060 \
        -p 3000:3000 \
        --mount "type=bind,source=$KEI_RUNTIME_SOCKET_PATH,target=$KEI_RUNTIME_SOCKET_PATH" \
        -e KEI_RUNTIME_SOCKET_PATH \
        -e KEI_RUNTIME_TOKEN \
        -e TWITCH_ID="$TWITCH_ID" \
        -e TWITCH_SECRET="$TWITCH_SECRET" \
        -e POSTGRES_URL="$POSTGRES_URL" \
        -e POSTGRES_VECTOR_URL="${POSTGRES_VECTOR_URL:-}" \
        -e LLAMA_CPP_PATH="$LLAMA_CPP_PATH" \
        -e MODEL="$MODEL" \
        -e OPENAI_API_KEY="test" \
        pedro-twitch-test /app/twitch -errorLevel debug

else
    echo "ERROR: Invalid service '$SERVICE'"
    echo "Usage: $0 [discord|twitch]"
    exit 1
fi
