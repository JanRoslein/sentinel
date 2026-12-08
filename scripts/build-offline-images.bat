@echo off
REM ============================================================================
REM Build all Sentinel deployment variants and save them as offline image archives
REM in the repo root. Same output layout as scripts\build-offline-images.sh — run on any
REM machine with Docker + network access.
REM
REM One archive per image (run.bat / run.sh load exactly the three their variant needs):
REM   pgvector16.tar(.gz)               -> pgvector/pgvector:pg16  (db service; pulled, not built)
REM   sentinel-api-cpu.tar(.gz)         -> sentinel-api-cpu        (shared by all variants)
REM   sentinel-embedder-cpu.tar(.gz)    -> CPU embedder            (torch 2.14.1+cpu)
REM   sentinel-embedder-gpu-old.tar(.gz)-> CUDA 12.6 embedder      (Maxwell..Hopper, sm_50..sm_90)
REM   sentinel-embedder-gpu-new.tar(.gz)-> CUDA 13.0 embedder      (Turing..Blackwell, sm_75..sm_120)
REM Note: Windows has no guaranteed gzip, so this script saves UNCOMPRESSED .tar files —
REM run.bat accepts both .tar and .tar.gz, so either layout works on the target machine.
REM ============================================================================
setlocal enabledelayedexpansion
cd /d "%~dp0..\"

if "%~1"=="" (set "OUT_DIR=.") else (set "OUT_DIR=%~1")
if not exist "!OUT_DIR!\" mkdir "!OUT_DIR!"

echo ==^> Building images (pulls base layers and pip wheels - needs network)
docker build -f Dockerfile.api -t sentinel-api-cpu . || goto :err
docker build -f Dockerfile.embedder -t sentinel-embedder-cpu . || goto :err
docker build -f Dockerfile.embedder.gpu-old -t sentinel-embedder-gpu-old . || goto :err
docker build -f Dockerfile.embedder.gpu-new -t sentinel-embedder-gpu-new . || goto :err
REM The compose files reference this exact tag for the db service - make sure it is present locally.
docker pull pgvector/pgvector:pg16 || goto :err

echo ==^> Saving image archives to !OUT_DIR!\
docker save -o "!OUT_DIR!\pgvector16.tar" pgvector/pgvector:pg16 || goto :err
docker save -o "!OUT_DIR!\sentinel-api-cpu.tar" sentinel-api-cpu || goto :err
docker save -o "!OUT_DIR!\sentinel-embedder-cpu.tar" sentinel-embedder-cpu || goto :err
docker save -o "!OUT_DIR!\sentinel-embedder-gpu-old.tar" sentinel-embedder-gpu-old || goto :err
docker save -o "!OUT_DIR!\sentinel-embedder-gpu-new.tar" sentinel-embedder-gpu-new || goto :err

echo.
echo ==^> Done:
dir /b "!OUT_DIR!"\*.tar

echo.
echo Offline deployment (no network needed on the target machine):
echo   copy this directory (compose files + run.bat/run.sh + the archives for your variant), then:
echo     run.bat             Windows - auto-detects CPU vs GPU variant
echo     ./run.sh            Linux/WSL
endlocal & exit /b 0

:err
echo BUILD FAILED - see messages above. >&2
endlocal & exit /b 1
