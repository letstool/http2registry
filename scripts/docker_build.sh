#!/bin/bash

IMAGE_TAG=letstool/http2registry:latest

docker build \
        -t "$IMAGE_TAG" \
       -f build/Dockerfile \
       .
