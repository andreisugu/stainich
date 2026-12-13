BINARY := stainich
VERSION := 1.0.0
GOENV := GOTOOLCHAIN=local CGO_ENABLED=0

.PHONY: all build test vet fmt tidy clean

all: vet test build

build:
	$(GOENV) go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o $(BINARY) ./cmd/stainich

test:
	$(GOENV) go test -v ./...

vet:
	$(GOENV) go vet ./...

fmt:
	gofmt -s -w cmd internal

tidy:
	$(GOENV) go mod tidy

clean:
	rm -f $(BINARY)
