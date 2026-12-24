FROM python:3.12-slim AS base
WORKDIR /app
ENV PYTHONDONTWRITEBYTECODE=1 HF_HUB_DISABLE_XET=1 HF_HUB_OFFLINE=1
RUN pip install --no-cache-dir 'onnx-asr[hub]==0.13.0'
# NVIDIA Parakeet TDT 0.6B v2, ONNX conversion by istupakov (CC BY 4.0).
ENV MODEL_REVISION=5ac8d5d6b28c87dea37b33896e08e89bf2d352cb
COPY NOTICE /app/NOTICE
EXPOSE 8090
CMD ["python", "server.py"]

FROM base AS cuda
RUN pip install --no-cache-dir 'onnxruntime-gpu[cuda,cudnn]==1.23.2'
RUN HF_HUB_OFFLINE=0 python -c "import os; from huggingface_hub import snapshot_download; snapshot_download('istupakov/parakeet-tdt-0.6b-v2-onnx',revision=os.environ['MODEL_REVISION'],local_dir='/model',allow_patterns=['config.json','vocab.txt','decoder_joint-model.onnx','encoder-model.onnx','encoder-model.onnx.data'])"
ENV WAKE_DEVICE=cuda
COPY server.py .
USER 10001:10001

FROM base AS cpu
RUN pip install --no-cache-dir onnxruntime==1.23.2
RUN HF_HUB_OFFLINE=0 python -c "import os; from huggingface_hub import snapshot_download; snapshot_download('istupakov/parakeet-tdt-0.6b-v2-onnx',revision=os.environ['MODEL_REVISION'],local_dir='/model',allow_patterns=['config.json','vocab.txt','*.int8.onnx'])"
COPY server.py test_server.py ./
USER 10001:10001
RUN python -m unittest test_server && python -c "import server; server.model=server.load_model('cpu'); assert not server.transcribe(bytes(server.CLIP_BYTES))"
