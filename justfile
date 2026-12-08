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
    # Capture each listing in a variable first: a failing command inside a
    # `for x in $(...)` word list is ignored even under errexit/pipefail.
    if ! pkgs=$(go list ./internal/...); then
        echo "fuzz: go list failed" >&2
        exit 1
    fi
    targets=()
    for pkg in $pkgs; do
        if ! listed=$(go test -list '^Fuzz' "$pkg"); then
            echo "fuzz: go test -list failed for $pkg" >&2
            exit 1
        fi
        while IFS= read -r fn; do
            targets+=("$pkg $fn")
        done < <(grep '^Fuzz' <<<"$listed" || true)
    done
    if [ "${#targets[@]}" -eq 0 ]; then
        echo "fuzz: no fuzz targets found under ./internal/..." >&2
        exit 1
    fi
    echo "fuzz: ${#targets[@]} targets"
    for target in "${targets[@]}"; do
        read -r pkg fn <<<"$target"
        echo "==> $pkg $fn ({{fuzztime}})"
        go test -run='^$' -fuzz="^${fn}$" -fuzztime="{{fuzztime}}" "$pkg"
    done

# Regenerate Go lexicon types and CBOR encoders from vendored upstream schemas
generate:
    go generate ./internal/lex/...

# Run go vet across all packages
vet:
    go vet ./...

# Run golangci-lint across all packages
lint:
    golangci-lint run ./...

# Check for unreachable Go functions
deadcode:
    #!/usr/bin/env bash
    set -euo pipefail
    findings=$(deadcode -test ./...)
    if [ -n "$findings" ]; then
        printf '%s\n' "$findings" >&2
        exit 1
    fi
