default:
    @just --list

# Build the thimble binary
build:
    go build -o thimble ./cmd/thimble

# Run all tests with the race detector
test:
    go test -race ./...

# Regenerate Go lexicon types and CBOR encoders from vendored upstream schemas
generate:
    go generate ./internal/lex/...

# Run go vet across all packages
vet:
    go vet ./...
