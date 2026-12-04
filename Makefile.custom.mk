##@ Development

BINARY := model-manager

.PHONY: build-linux-amd64
build-linux-amd64: ## Build the linux/amd64 binary the Dockerfile expects, stamped into pkg/project as the release pipeline does (version from gitsemver).
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s $(LDFLAGS)" -o $(BINARY)-linux-amd64 .

.PHONY: docker-build
docker-build: build-linux-amd64 ## Build a local dev image (TAG=model-manager:dev).
	docker build --build-arg TARGETOS=linux --build-arg TARGETARCH=amd64 -t $(or $(TAG),model-manager:dev) .

.PHONY: test-race
test-race: ## Run tests with the race detector.
	go test -race ./...

.PHONY: tools-doc
tools-doc: ## Regenerate docs/tools.md from the registered tools (the test TestToolsDocIsCurrent keeps it current).
	TOOLS_DOC_UPDATE=1 go test -count=1 -run TestToolsDocIsCurrent ./internal/api

##@ Helm

.PHONY: helm-dependencies
helm-dependencies: ## Fetch the library at the version pinned in Chart.lock.
	HELM_PLUGINS="$(HOME)/.cache/tmp/empty-helm-plugins" helm --kube-context render-only dependency build helm/model-manager

helm-lint helm-template helm-verify helm-test: helm-dependencies

.PHONY: helm-lint
helm-lint: ## Lint the chart.
	HELM_PLUGINS="$(HOME)/.cache/tmp/empty-helm-plugins" helm --kube-context render-only lint helm/model-manager

.PHONY: helm-template
helm-template: ## Render the chart with defaults.
	HELM_PLUGINS="$(HOME)/.cache/tmp/empty-helm-plugins" helm --kube-context render-only template model-manager helm/model-manager

.PHONY: helm-schema
helm-schema: ## Regenerate values.schema.json (needs the helm schema plugin and schemalint).
	helm schema --config helm/model-manager/.schema.yaml
	python3 -c 'import json,sys; h=lambda o: {**{k:v for k,v in o.items() if k!="additionalProperties"},"unevaluatedProperties":False} if ("$$ref" in o and o.get("additionalProperties") is False) else o; p=sys.argv[1]; f=open(p,encoding="utf-8"); d=json.load(f,object_hook=h); f.close(); f=open(p,"w",encoding="utf-8"); json.dump(d,f); f.close()' helm/model-manager/values.schema.json
	schemalint normalize helm/model-manager/values.schema.json -o helm/model-manager/values.schema.json --force

.PHONY: helm-docs
helm-docs: ## Regenerate the chart README.
	helm-docs --chart-search-root=helm --sort-values-order=file

.PHONY: helm-verify
helm-verify: ## Render assertions for the chart (hack/verify-chart.sh).
	hack/verify-chart.sh
