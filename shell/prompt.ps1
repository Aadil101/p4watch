<#
.SYNOPSIS
  Puts the p4watch answer in front of your PowerShell prompt, inside the
  workspace only.

.EXAMPLE
  . .\shell\prompt.ps1 -Root C:\path\to\workspace -Exe C:\path\to\p4status.exe

  p4:*3 PS C:\path\to\workspace>

  p4:ok   nothing differs from what you synced
  p4:*3   3 files differ
  p4:*3?  3 files differed, but newer changes are not checked yet, or the
          daemon's latest check failed
  p4:?    unknown: the daemon is down, still starting, failing, or catching up
#>
param(
  [Parameter(Mandatory)] [string] $Root,
  [string] $Exe = 'p4status',
  [string] $Url = 'http://127.0.0.1:7778/summary'
)

& {
  # Loading this twice must not add the segment twice.
  if (-not $global:P4WatchOldPrompt) { $global:P4WatchOldPrompt = $function:prompt }
  $sep = [IO.Path]::DirectorySeparatorChar
  # Let cd spell the root, because $PWD is compared against it below and cd
  # rewrites what it is given (short names like RUNNER~1, relative paths).
  Push-Location -LiteralPath $Root -ErrorAction Stop
  $inside = $PWD.ProviderPath.TrimEnd('\', '/') + $sep
  Pop-Location

  $function:global:prompt = {
    # Your own prompt goes first, so that it still sees the last exit code, and
    # running p4status must not replace that code.
    $text = -join (& $global:P4WatchOldPrompt)
    $exit = $global:LASTEXITCODE

    $here = $PWD.ProviderPath + $sep
    if ($here.StartsWith($inside, [StringComparison]::OrdinalIgnoreCase)) {
      $state = try { & $Exe -url $Url } catch { 'p4:?' }
      $color = switch -Regex ($state) {
        '\?$'     { 90; break }  # grey
        '^p4:ok$' { 32; break }  # green
        default   { 33 }         # amber
      }
      $esc = [char]27
      $text = "$esc[${color}m$state$esc[0m $text"
    }

    $global:LASTEXITCODE = $exit
    $text
  }.GetNewClosure()
}
