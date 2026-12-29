.PHONY: build test vet fmt check clean

GO ?= go

build:
	mkdir -p dist
	$(GO) build -trimpath -o dist/digitalwilld ./cmd/digitalwilld
	$(GO) build -trimpath -o dist/dw ./cmd/dw

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

check: vet test build

clean:
	rm -rf dist
