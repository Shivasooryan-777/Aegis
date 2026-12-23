# Runs Go with every cache and data folder kept inside this project.
$root = Split-Path -Parent $PSScriptRoot
$env:GOPATH     = Join-Path $root ".cache\gopath"
$env:GOMODCACHE = Join-Path $root ".cache\gopath\pkg\mod"
$env:GOCACHE    = Join-Path $root ".cache\go-build"
$env:GOTMPDIR   = Join-Path $root ".cache\tmp"
# Go keeps usage counters under APPDATA. This change lasts only for this script.
$env:APPDATA    = Join-Path $root ".cache\appdata"
# Use the installed Go. Never download another version.
$env:GOTOOLCHAIN = "local"
$env:GOMAXPROCS = "4"
$env:GOMEMLIMIT = "512MiB"
New-Item -ItemType Directory -Force $env:GOTMPDIR, $env:APPDATA | Out-Null
& go @args
exit $LASTEXITCODE
