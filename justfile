default:
    @just --list

# Build the thimble binary
build:
    go build -o thimble ./cmd/thimble

# Run all Rapid property tests and fuzz seed corpora with the race detector
test:
    go test -race -count=1 ./...

# Run Rapid property tests with a higher check budget (optional seed for replay)
proptest checks="500" seed="":
    #!/usr/bin/env bash
    set -euo pipefail
    args=(-race -count=1 ./... -rapid.checks={{checks}})
    if [ -n "{{seed}}" ]; then
        args+=(-rapid.seed={{seed}})
    fi
    go test "${args[@]}"

# Run every native Go fuzz target across the repository for fuzztime each
fuzz fuzztime="5s":
    #!/usr/bin/env bash
    set -euo pipefail
    for pkg in $(go list ./internal/...); do
        for fn in $(go test -list '^Fuzz' "$pkg" | grep '^Fuzz' || true); do
            echo "==> $pkg $fn ({{fuzztime}})"
            go test -run='^$' -fuzz="^${fn}$" -fuzztime="{{fuzztime}}" "$pkg"
        done
    done

# Regenerate Go lexicon types and CBOR encoders from vendored upstream schemas
generate:
    go generate ./internal/lex/...

# Run go vet across all packages
vet:
    go vet ./...
