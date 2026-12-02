param([string]$Go = 'go')

$ErrorActionPreference = 'Stop'
$container = docker run --detach --rm --publish '127.0.0.1::5432' `
    --env 'POSTGRES_DB=erabooru_test' --env 'POSTGRES_USER=erabooru' `
    --env 'POSTGRES_PASSWORD=erabooru_test' pgvector/pgvector:pg16
if ($LASTEXITCODE -ne 0 -or $container -notmatch '^[0-9a-f]{64}$') {
    throw 'Could not start the pgvector test container.'
}

$previousDsn = $env:TEST_DATABASE_DSN
try {
    $deadline = (Get-Date).AddSeconds(45)
    do {
        $binding = docker port $container 5432/tcp 2>$null
        if ($LASTEXITCODE -eq 0 -and $binding -match '^127\.0\.0\.1:(\d+)$') { break }
        if ((Get-Date) -ge $deadline) { throw 'Could not find the pgvector test port.' }
        Start-Sleep -Milliseconds 500
    } while ($true)
    $port = $Matches[1]
    do {
        docker exec $container pg_isready -q -h 127.0.0.1 -U erabooru -d erabooru_test
        if ($LASTEXITCODE -eq 0) { break }
        if ((Get-Date) -ge $deadline) { throw 'The pgvector test database did not start.' }
        Start-Sleep -Milliseconds 500
    } while ($true)

    $env:TEST_DATABASE_DSN = "postgres://erabooru:erabooru_test@127.0.0.1:$port/erabooru_test?sslmode=disable"
    # Database integration packages share this disposable database.
    & $Go test -count=1 -p 1 ./cmd/... ./internal/...
    $testExit = $LASTEXITCODE
} finally {
    $env:TEST_DATABASE_DSN = $previousDsn
    docker stop $container | Out-Null
}
exit $testExit
