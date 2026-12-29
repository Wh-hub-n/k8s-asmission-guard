IMAGE ?= k8s-admission-guard:dev
NAMESPACE ?= guard-system
RELEASE ?= k8s-admission-guard
CHART := charts/k8s-admission-guard

.PHONY: test race vet build docker-build helm-lint install uninstall demo demo-cleanup e2e e2e-local

test:
	go test ./...

race:
	go test -race ./...

vet:
	go vet ./...

build:
	go build -o bin/guard ./cmd/server

docker-build:
	docker build -t $(IMAGE) .

helm-lint:
	helm lint $(CHART)
	helm template k8s-admission-guard $(CHART) >/dev/null

install:
	NAMESPACE=$(NAMESPACE) RELEASE=$(RELEASE) ./deploy/install.sh

uninstall:
	helm uninstall $(RELEASE) -n $(NAMESPACE)

e2e:
	NAMESPACE=$(NAMESPACE) RELEASE=$(RELEASE) ./deploy/kind/e2e.sh

e2e-local:
	go test -v ./test/e2e

demo:
	./deploy/kind/demo.sh

demo-cleanup:
	./deploy/kind/cleanup.sh
