param(
    [Parameter(Mandatory=$true)][string]$OutDir,
    [string]$CacheDir=(Join-Path $PSScriptRoot '..\..\.tmp\cg3-shell')
)
$ErrorActionPreference='Stop'
$OutDir=[IO.Path]::GetFullPath($OutDir)
$CacheDir=[IO.Path]::GetFullPath($CacheDir)
$support=Join-Path $OutDir 'support'
[IO.Directory]::CreateDirectory($CacheDir) | Out-Null
[IO.Directory]::CreateDirectory($support) | Out-Null
$version='1.0.4370.26'
$expected='1c0dacac84b70109b3fd42f90c53a0ba942abc3a87590d7a4e0ccd86e4a06cf4'
$pkg=Join-Path $CacheDir "webview2.$version.nupkg"
if(!(Test-Path -LiteralPath $pkg)){
    $url="https://api.nuget.org/v3-flatcontainer/microsoft.web.webview2/$version/microsoft.web.webview2.$version.nupkg"
    $temp=Join-Path $CacheDir ('webview2.'+[Guid]::NewGuid().ToString('N')+'.part')
    $client=[Net.WebClient]::new()
    try{
        $client.DownloadFile($url,$temp)
        if((Get-FileHash -LiteralPath $temp -Algorithm SHA256).Hash -ne $expected){throw 'Unexpected Microsoft.Web.WebView2 download digest'}
        [IO.File]::Move($temp,$pkg)
    }finally{
        $client.Dispose()
        if(Test-Path -LiteralPath $temp){Remove-Item -LiteralPath $temp -Force}
    }
}
if((Get-FileHash -LiteralPath $pkg -Algorithm SHA256).Hash -ne $expected){throw 'WebView2 SDK package checksum failed'}
Add-Type -AssemblyName System.IO.Compression.FileSystem
$zip=[IO.Compression.ZipFile]::OpenRead($pkg)
try{
    $entries=@{
        'lib/net462/Microsoft.Web.WebView2.Core.dll'='Microsoft.Web.WebView2.Core.dll'
        'lib/net462/Microsoft.Web.WebView2.WinForms.dll'='Microsoft.Web.WebView2.WinForms.dll'
        'runtimes/win-x64/native/WebView2Loader.dll'='WebView2Loader.dll'
        'LICENSE.txt'='WebView2-LICENSE.txt'
    }
    foreach($path in $entries.Keys){
        $entry=$zip.GetEntry($path)
        if($null -eq $entry){throw "Missing SDK entry: $path"}
        [IO.Compression.ZipFileExtensions]::ExtractToFile($entry,(Join-Path $support $entries[$path]),$true)
    }
}finally{$zip.Dispose()}
$fx=Join-Path $env:WINDIR 'Microsoft.NET\Framework64\v4.0.30319'
$runner=Join-Path $support 'CandyGuard.UI.exe'
$icon=Join-Path $PSScriptRoot '..\candy.ico'
$manifest=Join-Path $PSScriptRoot 'window.manifest'
$csharp=Join-Path $PSScriptRoot 'Window.cs'
& "$fx\csc.exe" /nologo /codepage:65001 /target:winexe /optimize+ /platform:x64 "/win32icon:$icon" "/win32manifest:$manifest" "/out:$runner" /r:System.Drawing.dll /r:System.Windows.Forms.dll "/r:$support\Microsoft.Web.WebView2.Core.dll" "/r:$support\Microsoft.Web.WebView2.WinForms.dll" $csharp
if($LASTEXITCODE -ne 0){throw 'Failed to compile the native desktop window.'}
Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'window.config') -Destination "$runner.config" -Force
"Windows desktop shell ready: $runner"
