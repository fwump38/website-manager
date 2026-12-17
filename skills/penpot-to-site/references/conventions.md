# Conventions (must match website-manager and the Penpot plugin)

## Output layout

```
index.html                 required, at the zip root
about.html, ...            other pages (one per board the user names); links are relative: href="about.html"
assets/css/site.css        the only stylesheet
```

- **No images in the pages zip.** Images live in `assets/images/` and come from the plugin's zip. A zip containing `index.html` but nothing under `assets/images/` is detected as "pages only": it replaces the pages and keeps the images already on the site. Putting images in this zip would make it a full-site replace.
- No `site.json`, no `<script>`, no external URLs (fonts, CDNs).
- Use root-relative paths for assets: `/assets/css/site.css`, `/assets/images/hero.webp`.

## Names from layers

Layer name → slug: lowercase ASCII, non-alphanumerics → `-`, trimmed. `Hero / Photo 2` → `hero-photo-2`. The same rule names image files, so an image layer called `Hero Photo` is `/assets/images/hero-photo.webp`. Duplicates get `-2`, `-3` in layer order.

Tag choice from the layer name (case-insensitive, first match), else by role:

| Layer name contains | Element |
|---|---|
| header, top bar | `<header>` |
| nav, menu | `<nav aria-label="…">` |
| hero, banner, intro | `<section class="hero">` with `<h1>` |
| main, content | `<main>` (one per page) |
| section, feature, about, services, gallery, testimonials, … | `<section>` with a heading |
| footer | `<footer>` |
| card, item, tile | `<article>` (in a list of siblings) or `<li>` inside `<ul>` |
| button, cta | `<a class="button">` for navigation, `<button>` only for real actions |
| title / heading text | `h1`–`h6` by visual rank, one `<h1>` per page |
| body text / paragraph | `<p>` |
| image layers (image fill) | `<picture>` (below) |

Class names are the layer slug (`.hero`, `.hero__title`): block for a named container, `block__element` for its children. Don't emit utility classes or Penpot ids.

## Layout translation

- Flex board → `display:flex`; `dir` → `flex-direction`; `rowGap`/`columnGap` → `gap`; padding → `padding`; `alignItems`/`justifyContent` map directly.
- Grid board → `display:grid` with `grid-template-columns/rows` from the track definitions; `columnGap`/`rowGap` → `gap`.
- Sizing: `fill` → `flex:1` / `width:100%`; `auto` → content size; `fix` → fixed `width` only when it is the point (e.g. a logo), otherwise `max-width`.
- Boards without a layout: derive flow from child order and spacing instead of `position:absolute`. Use absolute positioning only for deliberate overlaps (badges, decorative shapes) and say so.
- Units: `rem` for type and spacing (16px = 1rem), `%`/`fr`/`clamp()` for widths. Container: `max-width` from the design's content width, centered, with side padding.
- Mobile-first: base styles stack vertically; add `@media (min-width: 48rem)` (and larger) to restore the design's multi-column layout.

## Tokens → CSS variables

All tokens go in one `:root {}` block at the top of `site.css`. Name = token name, dots → hyphens, prefixed by type when not already:

| Token | CSS |
|---|---|
| `color.brand.primary` = `#7C3AED` | `--color-brand-primary: #7c3aed;` |
| `spacing.md` = `16` | `--spacing-md: 1rem;` |
| `fontSizes.h1` = `48` | `--font-size-h1: 3rem;` |
| `fontFamilies.body` | `--font-family-body: "Inter", system-ui, sans-serif;` |
| `borderRadius.card` = `12` | `--radius-card: 0.75rem;` |
| `shadow.card` | `--shadow-card: …;` |

Reference tokens with `var(--…)` everywhere; a literal that equals a token's value is a bug. Token references (`{color.primary}`) become `var(--color-primary)` aliases, not copied values. Use `resolvedValue` for the final number. If a token set is inactive, ignore it.

Fonts: use the design's family with a system fallback stack. Don't link a font CDN. If the font isn't a system font, tell the user it needs self-hosting (they can add `assets/fonts/` themselves).

## Images

The plugin outputs, per image layer with base name `<n>`: `<n>.webp`, `<n>.png`, plus `<n>-800.*` and `<n>-1200.*` only when narrower than the full size. Use exactly this markup (the full-size `width`/`height` come from the layer's size at the plugin's export scale; use the layer's design size ×1 unless the user chose 2×):

```html
<picture>
  <source type="image/webp"
    srcset="/assets/images/<n>-800.webp 800w, /assets/images/<n>-1200.webp 1200w, /assets/images/<n>.webp 1600w"
    sizes="100vw" />
  <source
    srcset="/assets/images/<n>-800.png 800w, /assets/images/<n>-1200.png 1200w, /assets/images/<n>.png 1600w"
    sizes="100vw" />
  <img alt="…" width="1600" height="900"
    src="/assets/images/<n>.png"
    decoding="async" loading="lazy" />
</picture>
```

- Drop `-800`/`-1200` entries that are ≥ the full width.
- Set `sizes` to the layout reality (`(min-width: 48rem) 50vw, 100vw`) instead of always `100vw` when the image doesn't span the screen.
- Write real `alt` text from context; `alt=""` only for purely decorative images.
- The first (above-the-fold) image: remove `loading="lazy"`.
- Always keep `width`/`height` attributes (prevents layout shift); CSS sets `max-width:100%; height:auto`.

## Checklist before zipping

- [ ] `index.html` at root; one `<h1>` per page; headings in order
- [ ] `<html lang="…">`, `<meta charset>`, viewport meta, `<title>`, meta description
- [ ] Landmarks: header / nav / main / footer where the design has them
- [ ] No `<script>`, no inline event handlers, no external URLs
- [ ] Every image path matches a layer slug; every image has `alt`
- [ ] All colors/spacing/type come from `:root` variables
- [ ] Focus styles for links/buttons; text/background contrast is sane
- [ ] Not-translated list ready for the user
