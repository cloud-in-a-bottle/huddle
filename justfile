default: build

# Install the client bundle, test deps, pre-commit hooks and playwright chromium.
setup: vendor
    uv sync
    uv run pre-commit install
    uv run playwright install chromium

# Copy the pinned livekit-client bundle into web/static/vendor (it is embedded into the binary).
vendor:
    npm ci --no-audit --no-fund
    mkdir -p web/static/vendor
    cp node_modules/livekit-client/dist/livekit-client.esm.mjs web/static/vendor/

# Build the binary.
build: vendor
    go build -o huddle ./cmd/huddle

# Fast checks: format, vet, unit tests, python lint.
check:
    gofmt -l -w .
    go vet ./...
    go test ./...
    uv run ruff check --fix .
    uv run ruff format .
    uv run mypy

# Full integration suite (builds the image and runs it behind the real router). Slow; CI runs it on every push.
test:
    env $(env | grep -oE '^(OPENHOST|BOTTLE)_[A-Z_]+' | sed 's/^/-u /') uv run pytest -x

# Build the container image.
image:
    podman build -t huddle .
