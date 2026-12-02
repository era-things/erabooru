# AGENTS Instructions

## Project Overview
Erabooru is a web application composed of a Go backend and a SvelteKit frontend. The backend exposes a REST API and background workers, while the frontend provides the user interface. Docker and docker-compose are used for local development and production builds.

From a user perspective, Erabooru works like a personal "booru" site. You upload images or videos and the system processes them in the background, generates previews, and indexes them for fast search. The web UI then lets you browse, tag and search your collection.

### Backend stack
- **Go 1.26**
- **Gin** HTTP framework
- **PGX** PostgreSQL driver
- **pgvector** extension for vector data
- Local filesystem storage for originals and previews
- **River** queue system – durable media processing and image embedding jobs run in the server
- **Disposable pgvector PostgreSQL** for integration tests

### Frontend stack
- **Svelte 5** (with rune syntax) and **SvelteKit 3**
- **TypeScript**
- **Vite** bundler
- **Prettier** and **ESLint** for formatting
- Uses the **runed** library for additional rune helpers

Related instructions for the `web/` directory (including the rune cheatsheet) live in [`web/AGENTS.md`](web/AGENTS.md).

## Repository layout
- `cmd/` – application server entrypoint (`cmd/server`)
- `internal/` – application packages
- `web/` – SvelteKit frontend
- `docs/` – operational and API documentation

## Common tasks
- `make prepare` – install Node packages and download Go modules
- `make dev` – start backend and frontend with hot reload
- `make prod` – build and run the full stack
- `make vet` / `go vet ./cmd/... ./internal/...` – run static analysis on Go code (add `-tags=embeddings` with `CGO_ENABLED=1` when checking ONNX embedding code)
- `make test` / `go test ./cmd/... ./internal/...` – run unit tests
- `make integration-test` – run the full Go suite against a disposable pgvector PostgreSQL container (integration tests live in `internal/integration` and `*_integration_test.go` files under `internal/api`, `internal/db`, and `internal/search`)

Before submitting changes that touch Go code, run `go vet ./...` and `go test ./...`. For frontend changes see the instructions in `web/AGENTS.md`.
