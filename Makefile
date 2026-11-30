# DigitalHub Envoy proxy. See README.md, docs/ and AGENTS.md.
#
# Everything deployed is rendered with gomplate into build/<env>/ from the
# templates in envoy/ and k8s/proxy/, with envs/<env>.yaml as the root context
# (and envoy/IMAGE for the pinned image).
# Deploy: make render && kubectl apply -k build/<env>

ENVOY_IMAGE := $(shell cat envoy/IMAGE)
# Every envs/<env>.yaml except the template.
ENVS        := $(filter-out template,$(basename $(notdir $(wildcard envs/*.yaml))))
GOMPLATE    := go run github.com/hairyhenderson/gomplate/v4/cmd/gomplate@v4.3.3
# Output path for each template: build/<env>/<name without .tmpl> (flat).
OUTPUT_MAP  := {{ .in | strings.TrimSuffix ".tmpl" }}

.PHONY: all render manifests validate check

all: check

## render: render every env into build/<env>/ (Envoy config first, then manifests)
render:
	@for env in $(ENVS); do \
	  if grep -n CHANGE_ME envs/$$env.yaml; then echo "FAIL: envs/$$env.yaml: replace every CHANGE_ME (see envs/template.yaml)"; exit 1; fi; \
	  out=build/$$env; rm -rf "$$out"; mkdir -p "$$out"; \
	  $(GOMPLATE) -c .=envs/$$env.yaml -d headers=envoy/headers.yaml \
	    --input-dir envoy --exclude IMAGE --exclude headers.yaml \
	    --output-map "$$out/"'$(OUTPUT_MAP)' || exit 1; \
	  RENDER_OUT=$$out $(GOMPLATE) -c .=envs/$$env.yaml --input-dir k8s/proxy \
	    --output-map "$$out/"'$(OUTPUT_MAP)' || exit 1; \
	  echo "rendered $$out: $$(ls $$out | tr '\n' ' ')"; \
	done

## manifests: kustomize every env into build/<env>/manifests.yaml (for review)
manifests: render
	@for env in $(ENVS); do \
	  kubectl kustomize build/$$env > build/$$env/manifests.yaml || exit 1; \
	  echo "wrote build/$$env/manifests.yaml"; \
	done

## validate: envoy --mode validate on every rendered env; fails on deprecated fields
validate: render
	@for env in $(ENVS); do \
	  echo "validate $$env ($(ENVOY_IMAGE))"; \
	  out=$$(docker run --rm -v "$(CURDIR)/build/$$env:/etc/envoy:ro" $(ENVOY_IMAGE) \
	         --mode validate -c /etc/envoy/envoy.yaml 2>&1); rc=$$?; \
	  echo "$$out" | grep -E "warning|error|critical|OK"; \
	  if [ $$rc -ne 0 ]; then echo "FAIL: $$env invalid"; exit 1; fi; \
	  if echo "$$out" | grep -q "Deprecated field"; then echo "FAIL: $$env uses deprecated fields"; exit 1; fi; \
	done

## check: render every env + Go vet + all tests (rendered-output checks, Lua
## unit tests). No Docker or kubectl needed: validate and manifests are optional.
check: render
	go vet ./...
	go test -count=1 ./...
