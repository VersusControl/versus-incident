# --- UI build stage: static JS/CSS is platform-independent ---
FROM --platform=$BUILDPLATFORM node:26-alpine AS ui-build
WORKDIR /ui
COPY ui/package.json ui/package-lock.json* ./
RUN if [ -f package-lock.json ]; then npm ci; else npm install; fi
COPY ui/ ./
RUN npm run build

# --- Build stage: cross-compile natively (no QEMU) ---
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS build
ARG TARGETOS
ARG TARGETARCH

WORKDIR /build

# Module graph only (cached unless go.mod/go.sum change)
COPY go.mod go.sum ./
RUN go mod download && go mod verify

# Source
COPY . .

# Drop in the freshly-built UI so //go:embed picks it up.
COPY --from=ui-build /ui/dist ./ui/dist

# Cross-compile for the target platform. Build the ./cmd package rather than
# naming cmd/main.go, so every non-test file in the package is compiled.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -installsuffix cgo -o /build/run ./cmd

# --- Final image ---
# No shell and no package manager. The base image brings the CA certificates and
# the time zones, and runs the process as user 65532. The digest names the image
# for every architecture.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /build/config /app/config
COPY --from=build /build/run /app/run

# File storage writes here. The folder belongs to the user the process runs as,
# and a new named volume takes over that owner. /srv is an empty folder.
COPY --from=build --chown=65532:65532 /srv /app/data

WORKDIR /app
CMD ["/app/run"]
