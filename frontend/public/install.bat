@echo off
echo ===========================================
echo  Installing NextDeploy CLI for Windows...
echo ===========================================

set "REPO=aynaash/NextDeploy"
set "BIN_NAME=nextdeploy.exe"
set "INSTALL_DIR=%USERPROFILE%\.nextdeploy\bin"

:: Create install directory if it doesn't exist
if not exist "%INSTALL_DIR%" mkdir "%INSTALL_DIR%"

:: Find the latest release tag from the /releases/latest redirect
:: (Location: .../releases/tag/vX.Y.Z). Unlike api.github.com, this is not
:: limited to 60 requests an hour per IP, so shared networks and CI work.
for /f "delims=" %%I in ('powershell -NoProfile -Command "[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12; $r = [Net.WebRequest]::Create('https://github.com/%REPO%/releases/latest'); $r.AllowAutoRedirect = $false; $resp = $r.GetResponse(); $loc = $resp.Headers['Location']; $resp.Close(); if ($loc -match '/releases/tag/(v[^/]+)$') { $Matches[1] }"') do set "LATEST_TAG=%%I"

if "%LATEST_TAG%"=="" (
    echo Could not find the latest release. Check your internet connection.
    exit /b 1
)

echo Latest Version: %LATEST_TAG%

:: Strip leading 'v' from tag for archive naming (e.g. v0.6.2 -> 0.6.2)
set "CLEAN_VERSION=%LATEST_TAG:~1%"

:: GoReleaser archive name: nextdeploy_VERSION_windows_amd64.zip (lowercase,
:: from name_template "{{ .Os }}" in .goreleaser.yml)
set "ARCHIVE_NAME=nextdeploy_%CLEAN_VERSION%_windows_amd64.zip"
set "ARCHIVE_URL=https://github.com/%REPO%/releases/download/%LATEST_TAG%/%ARCHIVE_NAME%"
set "TMP_ZIP=%TEMP%\%ARCHIVE_NAME%"

echo Downloading %ARCHIVE_NAME%...
powershell -Command "Invoke-WebRequest -Uri '%ARCHIVE_URL%' -OutFile '%TMP_ZIP%'"

if not exist "%TMP_ZIP%" (
    echo Error: Download failed. Could not download %ARCHIVE_NAME%.
    exit /b 1
)

:: Verify the archive against the release's checksums.txt before extracting.
set "CHECKSUMS_URL=https://github.com/%REPO%/releases/download/%LATEST_TAG%/checksums.txt"
echo Verifying checksum...
powershell -NoProfile -Command "$ErrorActionPreference='Stop'; $f = Join-Path $env:TEMP 'nextdeploy_checksums.txt'; Invoke-WebRequest -UseBasicParsing -Uri '%CHECKSUMS_URL%' -OutFile $f; $line = Get-Content $f | Where-Object { ($_ -split '\s+')[1] -eq '%ARCHIVE_NAME%' } | Select-Object -First 1; Remove-Item $f; if (-not $line) { Write-Host 'Error: %ARCHIVE_NAME% not found in checksums.txt'; exit 1 }; $want = ($line -split '\s+')[0].ToLower(); $got = (Get-FileHash -Algorithm SHA256 -Path '%TMP_ZIP%').Hash.ToLower(); if ($want -ne $got) { Write-Host ('Error: checksum mismatch. Expected ' + $want + ', got ' + $got); exit 1 }"
if errorlevel 1 (
    del "%TMP_ZIP%"
    exit /b 1
)

echo Extracting...
powershell -Command "Expand-Archive -Path '%TMP_ZIP%' -DestinationPath '%INSTALL_DIR%' -Force"
del "%TMP_ZIP%"

if exist "%INSTALL_DIR%\%BIN_NAME%" (
    echo ===========================================
    echo [SUCCESS] NextDeploy CLI installed successfully!
    echo Installed to: %INSTALL_DIR%\%BIN_NAME%
    
    :: Add to PATH using PowerShell so it persists
    powershell -Command "$p = [Environment]::GetEnvironmentVariable('PATH', 'User'); if ($p -notmatch [regex]::Escape('%INSTALL_DIR%')) { [Environment]::SetEnvironmentVariable('PATH', $p + ';%INSTALL_DIR%', 'User'); Write-Host 'Added to PATH.' }"
    
    echo Please restart your terminal to use 'nextdeploy'.
    echo ===========================================
) else (
    echo [ERROR] Installation failed. Could not find extracted executable.
    exit /b 1
)
