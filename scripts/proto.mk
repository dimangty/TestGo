# Include from the repository-root Makefile. PROTOC may name a local copy of
# the pinned compiler; its standard protobuf include files must be installed.
PROTOC ?= protoc
PROTOC_VERSION := 36.2
PROTOC_GEN_GO_VERSION := v1.36.10
PROTOC_GEN_GO_GRPC_VERSION := v1.5.1
PROTOC_GEN_GRPC_GATEWAY_VERSION := v2.27.2

.PHONY: gen-proto
gen-proto:
	@set -eu; \
	actual="$$("$(PROTOC)" --version)"; \
	if [ "$$actual" != "libprotoc $(PROTOC_VERSION)" ]; then \
		printf 'gen-proto: expected libprotoc %s, got %s\n' '$(PROTOC_VERSION)' "$$actual" >&2; \
		exit 1; \
	fi; \
	bin="$$(mktemp -d "$${TMPDIR:-/tmp}/myposts-proto.XXXXXX")"; \
	trap 'rm -rf "$$bin"' EXIT; \
	export GOBIN="$$bin" GOWORK=off GOFLAGS=; \
	go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION); \
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION); \
	go install github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-grpc-gateway@$(PROTOC_GEN_GRPC_GATEWAY_VERSION); \
	"$(PROTOC)" -I api/proto -I api/third_party/googleapis \
		--plugin=protoc-gen-go="$$bin/protoc-gen-go" \
		--plugin=protoc-gen-go-grpc="$$bin/protoc-gen-go-grpc" \
		--plugin=protoc-gen-grpc-gateway="$$bin/protoc-gen-grpc-gateway" \
		--go_out=. --go_opt=module=myposts \
		--go-grpc_out=. --go-grpc_opt=module=myposts \
		--grpc-gateway_out=. --grpc-gateway_opt=module=myposts,allow_patch_feature=false \
		api/proto/auth/auth.proto api/proto/posts/posts.proto
