@echo off
REM ===========================================================================
REM Sentinel — offline start (Windows / Docker Desktop)
REM
REM Loads the offline image bundle from .\dist\images into Docker and starts the
REM stack with docker compose. Novice-friendly: no argument needed (auto-detects
REM the CPU vs GPU variant), or force one:  docker.bat cpu | gpu-old | gpu-new
REM
REM Re-running the script is safe: already-loaded images are skipped and an
REM already-running stack is left as-is.
REM ===========================================================================
setlocal enabledelayedexpansion
cd /d "%~dp0"

set "VARIANT="
set "COMPOSE_FILE=docker-compose.yml"
set /a WAIT_COUNT=0

if "%~1"=="" goto :autodetect
if "%~1"=="cpu" goto :pick_cpu
if "%~1"=="gpu-old" goto :pick_gpu_old
if "%~1"=="gpu-new" goto :pick_gpu_new
echo ERROR: Unknown variant "%~1" - expected one of: cpu, gpu-old, gpu-new. & exit /b 1

:pick_cpu
set "VARIANT=cpu"
goto :picked

:pick_gpu_old
set "VARIANT=gpu-old"
goto :picked

:pick_gpu_new
set "VARIANT=gpu-new"
goto :picked

:autodetect
set "VARIANT=cpu"
where nvidia-smi >nul 2>nul
if not errorlevel 1 goto :detect_gpu
goto :picked

:detect_gpu
nvidia-smi --query-gpu=compute_cap --format=csv,noheader >nul 2>nul
if not errorlevel 1 goto :read_cap
goto :picked

:read_cap
for /f "tokens=1" %%A in ('nvidia-smi --query-gpu=compute_cap --format=csv,noheader') do set "CC=%%A"
set "MAJOR=!CC:~0,1!"
if !MAJOR! geq 7 goto :picked_gpu_new
goto :picked_gpu_old

:picked_gpu_new
set "VARIANT=gpu-new"
goto :picked

:picked_gpu_old
set "VARIANT=gpu-old"
goto :picked

:picked
if "%VARIANT%"=="cpu" set "COMPOSE_FILE=docker-compose.yml"
if "%VARIANT%"=="gpu-old" set "COMPOSE_FILE=docker-compose.gpu-old.yml"
if "%VARIANT%"=="gpu-new" set "COMPOSE_FILE=docker-compose.gpu-new.yml"
goto :checkdocker

:checkdocker
where docker >nul 2>nul
if errorlevel 1 goto :no_docker
docker info >nul 2>nul
if errorlevel 1 goto :no_daemon
docker compose version >nul 2>nul
if errorlevel 1 goto :no_compose
goto :gpu_preflight

:no_docker
echo ERROR: Docker was not found on PATH. Install Docker Desktop first. & exit /b 1

:no_daemon
echo ERROR: The Docker daemon is not running. Start Docker Desktop and re-run this script. & exit /b 1

:no_compose
echo ERROR: The "docker compose" plugin was not found. Update Docker Desktop. & exit /b 1

:gpu_preflight
if "%VARIANT%"=="cpu" goto :load_images
where nvidia-smi >nul 2>nul
if errorlevel 1 goto :no_nvidia
where nvidia-container-cli >nul 2>nul
if errorlevel 1 goto :no_nvidia_ct
goto :load_images

:no_nvidia
echo ERROR: Variant %VARIANT% requires an NVIDIA driver, but nvidia-smi was not found. & exit /b 1

:no_nvidia_ct
echo ERROR: NVIDIA Container Toolkit is missing (nvidia-container-cli not found). Install it: https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html & exit /b 1

:load_images
if "%VARIANT%"=="cpu" goto :load_cpu
if "%VARIANT%"=="gpu-old" goto :load_gpuold
goto :load_gpunew

:load_cpu
echo Loading image bundle from dist\images ...
if exist "dist\images\sentinel-offline-cpu.tar.gz" (
    docker load -i dist\images\sentinel-offline-cpu.tar.gz
) else (
    docker load -i dist\images\sentinel-offline-cpu.tar
)
goto :up

:load_gpuold
if exist "dist\images\sentinel-offline-gpu-old.tar.gz" (
    docker load -i dist\images\sentinel-offline-gpu-old.tar.gz
) else (
    docker load -i dist\images\sentinel-offline-gpu-old.tar
)
goto :up

:load_gpunew
if exist "dist\images\sentinel-offline-gpu-new.tar.gz" (
    docker load -i dist\images\sentinel-offline-gpu-new.tar.gz
) else (
    docker load -i dist\images\sentinel-offline-gpu-new.tar
)
goto :up

:up
echo Starting the Sentinel stack...
docker compose -f %COMPOSE_FILE% up -d

:wait
set /a WAIT_COUNT+=1
if %WAIT_COUNT% GTR 90 goto :wait_fail
timeout /t 2 /nobreak >nul
curl -sf http://localhost:8080/healthz >nul 2>nul
if errorlevel 1 goto :wait
goto :healthy

:wait_fail
echo ERROR: The stack did not become healthy in time. & exit /b 1

:healthy
echo.
echo Sentinel is up:   http://localhost:8080
echo Health check:     curl -s localhost:8080/healthz        (api + embedder + db)
if "%VARIANT%"=="cpu" goto :done
echo GPU in use?      curl -s localhost:8001/healthz       (expect "device":"cuda")
:done
exit /b 0
