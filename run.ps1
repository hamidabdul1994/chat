# run.ps1 — setup and start GoChat
Set-Location $PSScriptRoot

Write-Host "Fetching dependencies..." -ForegroundColor Cyan
go mod tidy
if ($LASTEXITCODE -ne 0) { Write-Host "ERROR: 'go mod tidy' failed" -ForegroundColor Red; exit 1 }

Write-Host "Building & starting server on http://localhost:8080 ..." -ForegroundColor Green
go run main.go
