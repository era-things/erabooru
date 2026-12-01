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
    $binding = docker port $container 5432/tcp
    if ($LASTEXITCODE -ne 0 -or $binding -notmatch '^127\.0\.0\.1:(\d+)$') {
        throw 'Could not find the pgvector test port.'
    }
    $port = $Matches[1]
    $deadline = (Get-Date).AddSeconds(45)
    do {
        docker exec $container pg_isready -q -h 127.0.0.1 -U erabooru -d erabooru_test
        if ($LASTEXITCODE -eq 0) { break }
        if ((Get-Date) -ge $deadline) { throw 'The pgvector test database did not start.' }
        Start-Sleep -Milliseconds 500
    } while ($true)

    $env:TEST_DATABASE_DSN = "postgres://erabooru:erabooru_test@127.0.0.1:$port/erabooru_test?sslmode=disable"
    # Database integration packages share this disposable database.
    & $Go test -count=1 -p 1 ./...
    $testExit = $LASTEXITCODE
} finally {
    $env:TEST_DATABASE_DSN = $previousDsn
    docker stop $container | Out-Null
}
exit $testExit
