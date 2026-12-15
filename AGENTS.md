# Repository instructions

- Use a focused branch and open a pull request for changes. Keep commits in English and use Conventional Commits.
- Use Go and the standard library. Add dependencies only when they materially improve the service.
- Keep README, developer documentation, pull requests, and user-facing service text in English.
- Keep `POST /ingest` compatible with Health Auto Export Workouts JSON v2 and `GET /activities.json` compatible with existing static-site consumers.
- Keep the filesystem journal replay deterministic. Managed mode keeps activity state in PostgreSQL and originals in the object archive. Publish imported activities after their originals have been stored.
- Keep ingest and read authentication separate. Never log credentials or include real workout payloads in fixtures.
- Keep browser code in `_web/src/` as strict TypeScript. Run `bun --cwd _web install --frozen-lockfile`, `bun --cwd _web run check`, and `bun --cwd _web run build` before the Go checks so Go can embed the compiled admin assets.
- Keep code formatted with `gofmt`. Run `go vet ./...` and `go test -race -covermode=atomic -coverpkg=./... -coverprofile=coverage.out ./...` before submitting changes. Use `./scripts/check-coverage.sh coverage.out` to enforce at least 90% overall statement coverage.
- Add regression tests for behavior changes. Use synthetic data in API and image smoke tests.
- Build Linux AMD64 and ARM64 images on matching native GitHub-hosted runners. Keep the release workflow manual and publish container images to GHCR.
