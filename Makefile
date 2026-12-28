VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build run test extension docker clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/gogetit ./cmd/gogetit

run:
	go run ./cmd/gogetit

test:
	go vet ./...
	go test -race ./...

extension:
	./extension/build.sh

docker:
	docker build --build-arg VERSION=$(VERSION) -t gogetit .

clean:
	rm -rf bin extension/dist
