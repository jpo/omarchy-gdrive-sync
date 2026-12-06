.PHONY: build install test vet tidy clean

BINARY := gdrive-sync
INSTALL_DIR ?= $(HOME)/.local/bin

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/$(BINARY) ./cmd/gdrive-sync

install: build
	install -Dm755 bin/$(BINARY) $(INSTALL_DIR)/$(BINARY)

test:
	go test -race -count=1 ./...

vet:
	go vet ./...

tidy:
	go mod tidy

clean:
	rm -rf bin
