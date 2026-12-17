---
name: penpot-to-site
description: Turn a Penpot board into a static website folder for website-manager (semantic HTML named from layers, no JavaScript, CSS variables from design tokens) and package it as a zip. Use when the user wants to build, export or update a website from a Penpot design, mentions website-manager, or asks to turn a Penpot board such as "Home / Desktop" into HTML/CSS.
---

# Penpot board → static site zip

Produces a **pages zip** (HTML + CSS, no images) from a Penpot board using the Penpot MCP. Images are handled separately by the **Site Image Export** Penpot plugin (see `penpot-plugin/` in the website-manager repo), which makes a second zip. The user drags both onto the site's Edit panel in website-manager; the dashboard detects each zip's type, so the order doesn't matter.

Read `references/conventions.md` before writing code. It defines the file layout, naming, token→CSS mapping and the `<picture>` markup that must match the plugin.

## Workflow

1. **Find the board.** Read the Penpot high-level overview first, then use `execute_code`. If the user named a board ("Home / Desktop") find it; otherwise use the selection, and ask only if it is genuinely ambiguous. Copy the shape(s) into `storage` immediately.
2. **Survey before writing.**
   - Structure: `penpotUtils.shapeStructure(board, 4)`; go deeper where needed.
   - Look at it: `export_shape` of the board (and sections) so the result can be compared with what the design actually looks like.
   - Tokens: `penpotUtils.tokenOverview()`. If there are no tokens, fall back to `penpot.library.local.colors` / `typographies`; only then to raw values.
   - Per element: `penpot.generateStyle(shape, { type: "css" })` and `penpot.generateMarkup(shape)` are good starting points, but **do not copy their output blindly**; they are absolute-position heavy. Translate layout intent instead (see conventions).
3. **Plan the page** in a short outline (sections, their semantic tags, class names, which layers are images and their final filenames) and show it to the user if the board is large or the naming is unclear. Layer names drive everything, so flag generic names (`Rectangle`, `Group 12`) and ask the user to rename them in Penpot, or propose names.
4. **Write the files** in the sandbox: `index.html`, extra pages if the user has more boards, `assets/css/site.css`. No JavaScript, no external requests (no CDN fonts, no analytics) unless the user asks.
5. **Check** (conventions.md has the checklist): no `<script>`, exactly one `<h1>`, alt text on every image, landmarks, valid heading order, every `src`/`srcset` path matches a layer-derived filename, CSS variables used instead of repeated literals.
6. **Zip it** with `scripts/make_zip.py <site-dir> site.zip`. It refuses to build if `index.html` is missing or if the folder contains images, scripts or `site.json`.
7. **Hand off**, in plain words:
   - "Run **Site Image Export** in Penpot with the board selected → it downloads `site-images.zip`."
   - "Drag `site.zip` and `site-images.zip` onto the site's Edit panel in website-manager, in either order."
   - List anything you could not translate (see below) and any assumption you made.

## Do not guess

- Don't invent colors, fonts, copy or spacing that aren't in the design. If something is missing, use a neutral default (black/white/system font) and say so.
- The design is usually one breakpoint (Desktop). Build mobile-first, derive sensible breakpoints, and **tell the user** responsive behavior is inferred, not designed.
- A contact form can't post to website-manager without JavaScript (`/api/contact` takes JSON). Render the form markup if the design has one, don't add a script, and tell the user it isn't wired up yet.
- Interactions/prototype flows in Penpot (overlays, hover states) become CSS `:hover`/`:focus-visible`, `<details>` or anchor links only where the design defines them. Anything else: list it as not translated.

## Updating an existing site

If the user wants to change a site that already exists, regenerate the whole pages zip (it replaces the pages and keeps the images already on the site). Don't hand-edit partial files.
