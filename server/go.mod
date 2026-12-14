module github.com/johnlrt/deliciouscow/server

go 1.27.3

require (
	github.com/coder/websocket v1.8.15
	github.com/google/uuid v1.6.0
	github.com/johnlrt/deliciouscow/contracts/generated/go v0.0.0
	github.com/redis/go-redis/v9 v9.23.0
	github.com/twmb/franz-go v1.22.4
	github.com/twmb/franz-go/pkg/kadm v1.20.1
	golang.org/x/crypto v0.59.0
)

replace github.com/johnlrt/deliciouscow/contracts/generated/go => ../contracts/generated/go

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/pierrec/lz4/v4 v4.1.34 // indirect
	github.com/twmb/franz-go/pkg/kmsg v1.15.2 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)
