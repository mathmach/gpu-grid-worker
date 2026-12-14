FROM golang:1.27-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/gpu-grid-worker ./cmd/worker

FROM nvidia/cuda:12.6.3-runtime-ubuntu24.04@sha256:92906d87596d638d35015c6353053121bd299d25943b875763321653884ba924
ENV DEBIAN_FRONTEND=noninteractive \
    NVIDIA_VISIBLE_DEVICES=all \
    NVIDIA_DRIVER_CAPABILITIES=compute,utility,graphics \
    GPU_GRID_DATA_DIR=/var/lib/gpu-grid-worker
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates tzdata libvulkan1 libglvnd0 libgl1 libglx0 libegl1 libx11-6 libxext6 libgomp1 \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /usr/share/vulkan/icd.d \
    && printf '{"file_format_version":"1.0.0","ICD":{"library_path":"libGLX_nvidia.so.0","api_version":"1.3"}}\n' > /usr/share/vulkan/icd.d/nvidia_icd.json \
    && rm -f /etc/machine-id /var/lib/dbus/machine-id \
    && groupadd --gid 10001 --system gpugrid \
    && useradd --uid 10001 --gid 10001 --system --home-dir /var/lib/gpu-grid-worker --shell /usr/sbin/nologin gpugrid \
    && mkdir -p /var/lib/gpu-grid-worker \
    && chown -R 10001:10001 /var/lib/gpu-grid-worker
COPY --from=builder /out/gpu-grid-worker /usr/local/bin/gpu-grid-worker
WORKDIR /var/lib/gpu-grid-worker
USER 10001:10001
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 CMD ["/usr/local/bin/gpu-grid-worker", "--healthcheck"]
ENTRYPOINT ["/usr/local/bin/gpu-grid-worker"]
CMD ["--headless", "--autostart"]
