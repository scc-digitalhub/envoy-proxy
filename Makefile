# DigitalHub Envoy proxy. See README.md, docs/ and AGENTS.md.
#
# Everything deployed comes from the Helm chart in chart/: Helm renders the
# Envoy config, the Lua filters' settings (dh_config.lua) and the manifests
# from chart/values.yaml and envs/<env>.yaml. The Lua filters are plain Lua.
# Deploy: helm upgrade --install <release> chart -n <namespace> -f envs/<env>.yaml
#     or: make render ENVS=<env> && kubectl apply -n <namespace> -f build/<env>/manifests.yaml

HELM ?= helm
# Every envs/<env>.yaml except the example.
ENVS := $(filter-out example,$(basename $(notdir $(wildcard envs/*.yaml))))
# Tunnel gateway image built by `make image` (local architecture). Releases
# build and push it for linux/amd64 and linux/arm64.
GATEWAY_IMAGE ?= ghcr.io/scc-digitalhub/tunnel-gateway:latest

.PHONY: all render lint validate test check image

all: check

## render: render every env into build/<env>/: manifests.yaml (everything to
## apply) and config/ (the ConfigMap's files as the pod sees them)
render:
	@for env in $(ENVS); do \
	  out=build/$$env; rm -rf "$$out"; mkdir -p "$$out"; \
	  $(HELM) template $$env chart -f envs/$$env.yaml > "$$out/manifests.yaml" || exit 1; \
	  go run ./tools/unpack "$$out/manifests.yaml" "$$out/config" || exit 1; \
	  echo "rendered $$out: manifests.yaml, config/ ($$(ls $$out/config | tr '\n' ' '))"; \
	done

## lint: helm lint --strict with every env's values
lint:
	@for env in $(ENVS); do \
	  $(HELM) lint --strict --quiet chart -f envs/$$env.yaml || exit 1; \
	done

## validate: envoy --mode validate on every rendered env, with the env's image
## and config dir; fails on deprecated fields (needs Docker). The env's Envoy
## image is the Deployment's first container image.
validate: render
	@for env in $(ENVS); do \
	  m=build/$$env/manifests.yaml; \
	  img=$$(sed -n 's/^ *image: "\(.*\)"$$/\1/p' $$m | head -n 1); \
	  dir=$$(sed -n 's/^ *mountPath: "\(.*\)"$$/\1/p' $$m); \
	  echo "validate $$env ($$img)"; \
	  out=$$(docker run --rm -e "LUA_PATH=$$dir/?.lua;;" -v "$(CURDIR)/build/$$env/config:$$dir:ro" $$img \
	         --mode validate -c $$dir/envoy.yaml 2>&1); rc=$$?; \
	  echo "$$out" | grep -E "warning|error|critical|OK"; \
	  if [ $$rc -ne 0 ]; then echo "FAIL: $$env invalid"; exit 1; fi; \
	  if echo "$$out" | grep -q "Deprecated field"; then echo "FAIL: $$env uses deprecated fields"; exit 1; fi; \
	done

## test: Lua unit tests only (Go only: no Helm, no render)
test:
	go test -count=1 ./test/lua

## image: build the tunnel gateway image for the local architecture (needs
## Docker); for a kind cluster: kind load docker-image $(GATEWAY_IMAGE)
image:
	docker build -f cmd/tunnel-gateway/Dockerfile -t $(GATEWAY_IMAGE) .

## check: lint + render every env + go vet + all tests (rendered-output checks,
## Lua unit tests, Go packages). Needs Go and Helm; no Docker or kubectl.
check: lint render
	go vet ./...
	go test -count=1 ./...
