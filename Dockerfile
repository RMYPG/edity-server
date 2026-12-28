# Keep the Go version in step with mise.toml.
FROM golang:1.27.2 AS build
WORKDIR /src

COPY go.* ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /edity-server ./cmd/edity-server
# The version that go.mod names, which the tests use too.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /migrate github.com/RMYPG/migrate/cmd/migrate

# The static image has no libc, so only statically linked binaries run on it.
FROM gcr.io/distroless/static-debian13:nonroot

COPY --from=build /edity-server /edity-server
# Brings the database up to date, before this image's server starts.
COPY --from=build /migrate /migrate
COPY internal/database/migrations /migrations

EXPOSE 8080
ENTRYPOINT ["/edity-server"]
