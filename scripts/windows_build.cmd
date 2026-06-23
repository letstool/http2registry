@echo off
go build ^
    -trimpath ^
    -ldflags="-s -w" ^
    -o .\out\http2registry.exe .\cmd\http2registry
