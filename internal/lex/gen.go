package lex

//go:generate sh -c "cd ../.. && go tool lexgen --build-file lexicons/lexgen.json --external-lexicons lexicons/com lexicons/org && go run internal/lex/cmd/cborgen/main.go"
