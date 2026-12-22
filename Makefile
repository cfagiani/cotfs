.PHONY: all build install test vet format clean tidy

all: clean tidy build install

build:
	go build ./...

install:
	go install ./...

test:
	go test -race -cover ./...

vet:
	go vet ./...

format:
	gofmt -s -w .

clean:
	go clean ./...
	rm -rf bin/

tidy:
	go mod tidy
	go mod download