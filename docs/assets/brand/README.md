# DSO brand assets

Mark: a container (hexagonal cube) holding a keyhole, with a two-arrow rotation ring.
Source of truth is the SVG masters; PNGs and `favicon.ico` are exports.

| File | Use |
|---|---|
| `dso-mark.svg`, `dso-mark-white.svg`, `dso-mark-mono.svg` | Symbol on light / dark / one-colour |
| `dso-horizontal.svg`, `dso-horizontal-white.svg` | Logo with wordmark (text is outlined, no font needed) |
| `dso-icon.svg` | App / favicon tile (mark only) |
| `dso-banner.svg` | 1280x640 social / banner |
| `png/`, `favicon.ico` | Raster exports |

Palette: navy `#12304A`, teal `#13B8A6`, small-text teal on light `#087E79`; on dark:
white `#F4F8FA`, teal `#3EDCCB`, descriptor `#66D9CC`.

Rules: keep proportions, leave clear space of at least the keyhole's width, no effects,
no recolouring. Below 24 px use the icon tile, never the wordmark. The dashboard mark is
`web/components/logo.tsx`; the favicon is `web/app/icon.svg` (embedded via `make webui-build`).
Design proposal only; not trademark clearance. Wordmark glyphs derive from Noto Sans Display Bold (SIL OFL).
