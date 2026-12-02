# Checking media before uploading

Before decoding or uploading a file, clients can compute its content ID and call
`HEAD /api/media/<id>`. The ID is the unseeded XXH3-128 hash of the exact file
bytes, encoded as 32 lowercase hexadecimal characters (high 64 bits first).
For example, the bytes `hashed` have ID `afd9fe2e29bcfac47456c5db865d13ef`.
Renaming a file does not change its ID.

The response has no body:

| Status | Meaning |
| --- | --- |
| 200 | An uploaded media record exists; skip decoding and transfer. |
| 404 | No media record exists; upload normally. |
| 400 | Invalid content ID. |
| 500 | Lookup failed; do not treat this as a missing file. |

Responses use `Cache-Control: no-store`. Network errors must also be reported
rather than treated as missing files.

Queued, processing and failed records count as existing, including hidden media.
Server-side processing failures should be retried through repair; uploading the
same bytes again does not restart processing. Deleted media returns 404 even if
background file cleanup has not finished. The check is advisory: uploads still
perform transactional duplicate detection if another client uploads concurrently.

External upload clients (such as companion folder watchers) can hash the exact
bytes they are about to upload, check this endpoint first, and skip decoding or
transfer on `200`. Missing records (`404`) follow the regular `POST /api/media`
upload or `POST /api/media/import` path, so files that failed client-side
preprocessing before uploading remain missing and can be retried on a later run.
