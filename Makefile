BINARY := bin/rhea
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X github.com/MikaelBrenner/rhea/internal/version.Version=$(VERSION) \
	-X github.com/MikaelBrenner/rhea/internal/version.Commit=$(COMMIT) \
	-X github.com/MikaelBrenner/rhea/internal/version.Date=$(DATE)

.PHONY: build test race vet lint bench loadtest docker clean

build:
	@mkdir -p bin
	go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY) ./cmd/rhea

test:
	go test -v ./...

race:
	go test -race -count=1 ./...

vet:
	go vet ./...

lint:
	golangci-lint run ./...

bench:
	go test -run=^$$ -bench=. -benchmem ./internal/...

loadtest:
	go run ./bench/loadtest

docker:
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) -t rhea:$(VERSION) .

clean:
	rm -rf bin dist
