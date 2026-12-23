# syntax=docker/dockerfile:1

# Build stage — compiles a static binary.
# Pinned by digest: a floating tag means two builds a week apart produce
# different images from identical source. Refresh with the tag when bumping Go.
FROM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
WORKDIR /src

# Module proxy settings (mirror install.sh). Override at build time if your
# network policy differs.
ENV GOFLAGS=-mod=readonly \
    GOPROXY=https://proxy.golang.org,direct \
    GOSUMDB=sum.golang.org \
    GOPRIVATE= \
    GOTOOLCHAIN=auto

COPY go.mod go.sum ./
RUN go mod download

COPY . .
# gen/ is committed and CI fails on drift against proto/, so regenerating here
# bought a guarantee CI already provides while making every image build depend
# on reaching the buf module registry. Build from the committed tree instead.
# -trimpath keeps absolute build paths out of the binary; -s -w drops the
# symbol table and DWARF, which the runtime image has no use for.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gortexa ./cmd/server

# Runtime stage — minimal image.
# The :nonroot variant, pinned by digest. The untagged image runs as uid 0; a
# static Go binary needs no root, so there is nothing to trade away.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/gortexa /gortexa
# The config carries a placeholder JWT secret the server refuses to boot with,
# so this layer holds no credential: inject the real one as
# GORTEXA_AUTH__JWT_SECRET at runtime.
COPY etc/config.yaml /etc/gortexa/config.yaml
ENV GORTEXA_CONFIG=/etc/gortexa/config.yaml
# cmd/server serves /openapi.json (server.openapi) from the cwd-relative
# gen/openapiv2 path, so the spec sits under the WORKDIR.
WORKDIR /
COPY gen/openapiv2/gortexa.swagger.json /gen/openapiv2/gortexa.swagger.json
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/gortexa"]
