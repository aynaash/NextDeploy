// Separate module on purpose: the repo's `go build ./...`, `go test ./...` and
// golangci-lint never see these filming demos, and they never ship.
module github.com/aynaash/nextdeploy/demo/ssrf

go 1.26.0
