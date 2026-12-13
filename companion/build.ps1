param([string]$Go='go',[string]$OutDir=(Join-Path $PSScriptRoot '..\artifacts\CandyGuard-3.2.4'))
$ErrorActionPreference='Stop'
Push-Location -LiteralPath $PSScriptRoot
try{
  $OutDir=[IO.Path]::GetFullPath($OutDir)
  [IO.Directory]::CreateDirectory($OutDir)|Out-Null
  if (Test-Path -LiteralPath (Join-Path $OutDir 'support\CockpitUI.exe')) { throw 'Choose a fresh output directory, not a 1.x release folder.' }
  & (Join-Path $PSScriptRoot 'desktop\build.ps1') -OutDir $OutDir
  & $Go test -count=1 ./...
  if($LASTEXITCODE){throw 'Tests failed'}
  & $Go vet ./...
  if($LASTEXITCODE){throw 'go vet failed'}
  & $Go build -trimpath -buildvcs=false -ldflags '-s -w -H=windowsgui' -o (Join-Path $OutDir 'CandyGuard.exe') .
  if($LASTEXITCODE){throw 'Build failed'}
  $goDir=& $Go env GOROOT
  Copy-Item -LiteralPath (Join-Path $goDir 'LICENSE') -Destination (Join-Path $OutDir 'Go-LICENSE.txt')
  $guide=Get-ChildItem -LiteralPath . -File -Filter '*.txt' | Where-Object Name -ne 'candy.txt' | Select-Object -First 1
  [IO.File]::WriteAllText((Join-Path $OutDir $guide.Name),[IO.File]::ReadAllText($guide.FullName),[Text.UTF8Encoding]::new($true))
  Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $OutDir 'CandyGuard.exe')
} finally {Pop-Location}
