FROM python:3.12-slim
RUN pip install --no-cache-dir tzdata
WORKDIR /app
COPY cronrun webui.py webui.html ./
ENV CRONRUN_DIR=/data
EXPOSE 8080
VOLUME /data
CMD ["python3", "webui.py", "--host", "0.0.0.0", "--port", "8080"]
