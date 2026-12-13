FROM python:3.12-slim AS base
WORKDIR /app
ENV PYTHONDONTWRITEBYTECODE=1 HF_HUB_DISABLE_XET=1
RUN pip install --no-cache-dir faster-whisper==1.2.1
RUN python -c "from faster_whisper import download_model; download_model('base.en', output_dir='/model')"
ENV HF_HUB_OFFLINE=1
COPY server.py .
USER 10001:10001
EXPOSE 8090
CMD ["python", "server.py"]

FROM base AS cuda
USER root
RUN pip install --no-cache-dir nvidia-cublas-cu12 'nvidia-cudnn-cu12==9.*'
ENV LD_LIBRARY_PATH=/usr/local/lib/python3.12/site-packages/nvidia/cublas/lib:/usr/local/lib/python3.12/site-packages/nvidia/cudnn/lib:/usr/local/lib/python3.12/site-packages/nvidia/cuda_nvrtc/lib
ENV WAKE_DEVICE=cuda
USER 10001:10001

FROM base AS cpu
