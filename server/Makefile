.PHONY: build test vet run

build:
	go build -o bin/cordova-server ./cmd/cordova-server
	go build -o bin/cordova-tokenizer ./cmd/tokenizer
	go build -o bin/cordova-migrate ./cmd/migrate
	go build -o bin/cordova-event-publisher ./cmd/event-publisher
	go build -o bin/cordova-ranker ./cmd/ranker
	go build -o bin/cordova-projections ./cmd/projections
	go build -o bin/cordova-payments ./cmd/payments

vet:
	go vet ./...

test: vet
	go test -race -v ./...

run:
	go run ./cmd/cordova-server
