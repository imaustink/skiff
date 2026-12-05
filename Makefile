VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test crds
build:
	go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o bin/skiff ./cmd/skiff

test:
	go test ./...

# Regenerate deploy/crds from api/v1alpha1.
crds:
	go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.23.0 crd paths=./api/... output:crd:dir=deploy/crds
	cd deploy/crds && { printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n'; ls skiff.kurpuis.com_*.yaml | sed 's/^/  - /'; } > kustomization.yaml
