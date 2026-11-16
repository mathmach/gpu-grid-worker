FROM golang:1.27-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/gpu-grid-worker ./cmd/worker

FROM nvidia/cuda:12.6.3-runtime-ubuntu24.04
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
    && mkdir -p /var/lib/gpu-grid-worker
COPY --from=builder /out/gpu-grid-worker /usr/local/bin/gpu-grid-worker
WORKDIR /var/lib/gpu-grid-worker
ENTRYPOINT ["/usr/local/bin/gpu-grid-worker"]
CMD ["--headless", "--autostart"]
