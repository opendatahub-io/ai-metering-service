ARG GOLANG_VERSION=1.26

ARG BUILDPLATFORM
ARG TARGETPLATFORM

FROM --platform=$BUILDPLATFORM registry.access.redhat.com/ubi9/go-toolset:$GOLANG_VERSION AS builder
# Certified Go Cryptographic Module (CMVP #5247). ubi9/go-toolset:1.26 defaults
# GOFIPS140=certified to v1.0.0; pin it so the image does not follow a later
# toolchain default. -tags no_openssl selects that module instead of the
# OpenSSL backend, which makes the toolchain compile in GODEBUG=fips140=auto.
# strictfipsruntime aborts startup when the host is in FIPS mode but that
# module was turned off.
ARG CGO_ENABLED=1
ARG GOEXPERIMENT=strictfipsruntime
ARG GOFIPS140=certified
ARG TARGETOS
ARG TARGETARCH
USER root
WORKDIR /workspace

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=${CGO_ENABLED} GOEXPERIMENT=${GOEXPERIMENT} GOFIPS140=${GOFIPS140} GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -trimpath -tags no_openssl -ldflags="-s -w" -o metering-service ./cmd/metering-service

FROM --platform=$TARGETPLATFORM registry.access.redhat.com/ubi9/ubi-minimal@sha256:ecb40c7bdfa5b0bb71e978c98c7cf56ce38edf1f8fb3561078acbc4b13698c07
WORKDIR /
COPY --from=builder /workspace/metering-service /metering-service

# Follow the host: FIPS crypto when /proc/sys/crypto/fips_enabled is 1, standard
# crypto otherwise. The Red Hat toolchain resolves "auto"; stock Go does not.
ENV GODEBUG=fips140=auto

EXPOSE 8080

USER 1001

ENTRYPOINT ["/metering-service"]
