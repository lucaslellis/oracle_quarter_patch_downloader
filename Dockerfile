# Use python:3.12-slim as the base image
FROM python:3.12-slim

# Set the working directory
WORKDIR /app

# Copy the script and other files
COPY oracle_quarter_patch_downloader.py .
COPY oraclepatchdownloader.py .
COPY requirements.txt .

# Install Python dependencies
RUN pip install --no-cache-dir -r requirements.txt

# Start with a bash shell for debugging
ENTRYPOINT [ "python3", "oracle_quarter_patch_downloader.py" ]