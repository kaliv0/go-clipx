# Test data

Fixtures used by the package tests.

## sample.* (custom-format fixtures)

Real-world files round-tripped through custom clipboard formats
(`clipx.Register(mime)`) to verify raw, byte-exact passthrough with
realistic content across common MIME types.

| File | MIME | Provenance |
|------|------|------------|
| `sample.html` | `text/html` | Downloaded from <https://example.com/> (IANA's reserved example domain) on 2026-06-07; stored verbatim. The page states "This domain is for use in documentation examples without needing permission," so it is safe to vendor. |
| `sample.pdf` | `application/pdf` | Generated locally with `pandoc` from a one-line Markdown source. |
| `sample.docx` | `application/vnd.openxmlformats-officedocument.wordprocessingml.document` | Generated locally with `pandoc` from a one-line Markdown source. |
| `sample.xlsx` | `application/vnd.openxmlformats-officedocument.spreadsheetml.sheet` | A minimal valid OOXML spreadsheet authored by hand and zipped. |

The generated files contain only placeholder content authored for this
repository, so they carry no third-party license.

## clipboard.png

The PNG fixture for the image read/write tests. Its bytes are also reused as a
real binary payload for the custom-format round-trip (under
`application/octet-stream`).
