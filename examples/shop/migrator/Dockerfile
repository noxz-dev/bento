# Works with a plain `docker build .` in a checkout. A pipeline that has compiled
# already replaces the first stage: --build-context build=<folder with migrator in it>
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /migrator .

FROM scratch
COPY --from=build /migrator /migrator
USER 65532:65532
ENTRYPOINT ["/migrator"]
