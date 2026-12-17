// Site Image Export: runs in Penpot's plugin sandbox (has `penpot`, no DOM).
// Finds the shapes with image fills inside the selection, exports each at the
// srcset widths website-manager's "Optimize Images" uses, and streams the bytes
// to the UI iframe, which packs and downloads the zip.
//
// Output layout (must match images.go in website-manager):
//   assets/images/<name>.webp / <name>.png            full size
//   assets/images/<name>-800.webp / -800.png          only if narrower than full
//   assets/images/<name>-1200.webp / -1200.png        only if narrower than full

penpot.ui.open('Site image export', 'ui.html', { width: 440, height: 620 });

const IMAGES_DIR = 'assets/images/';
const GENERIC_NAME = /^(rectangle|ellipse|image|board|group|path|frame|shape)(\s*\d+)?$/i;

// Lowercase, ASCII, hyphen-separated: "Hero / Photo 2" -> "hero-photo-2".
function slug(name) {
  return String(name)
    .normalize('NFKD')
    .replace(/[̀-ͯ]/g, '')
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '') || 'image';
}

function hasImageFill(shape) {
  return Array.isArray(shape.fills) && shape.fills.some((f) => f && f.fillImage);
}

function walk(shape, out) {
  if (shape.hidden) return;
  if (hasImageFill(shape)) out.push(shape);
  if (Array.isArray(shape.children)) shape.children.forEach((c) => walk(c, out));
}

// id -> shape, rebuilt on every scan.
let found = new Map();

function scan() {
  const roots = penpot.selection || [];
  const shapes = [];
  roots.forEach((r) => walk(r, shapes));

  const used = new Map();
  const images = shapes.map((s) => {
    let base = slug(s.name);
    const n = (used.get(base) || 0) + 1;
    used.set(base, n);
    if (n > 1) base = `${base}-${n}`;
    return {
      id: s.id,
      layer: s.name,
      base,
      width: Math.round(s.width),
      height: Math.round(s.height),
      generic: GENERIC_NAME.test(s.name.trim()),
    };
  });
  found = new Map(shapes.map((s) => [s.id, s]));
  penpot.ui.sendMessage({
    type: 'scan',
    selection: roots.map((r) => r.name),
    images,
  });
}

// Same markup as images.go generatePictureHTML.
function pictureHTML(base, width, height, sizes, png) {
  const p = '/' + IMAGES_DIR;
  const webp = [], pngs = [];
  sizes.filter((w) => w < width).forEach((w) => {
    webp.push(`${p}${base}-${w}.webp ${w}w`);
    pngs.push(`${p}${base}-${w}.png ${w}w`);
  });
  webp.push(`${p}${base}.webp ${width}w`);
  pngs.push(`${p}${base}.png ${width}w`);
  const fallback = png
    ? `${p}${base}.png`
    : `${p}${base}.webp`;
  return `<picture>
  <source type="image/webp"
    srcset="${webp.join(', ')}"
    sizes="100vw" />
${png ? `  <source
    srcset="${pngs.join(', ')}"
    sizes="100vw" />
` : ''}  <img alt="" width="${width}" height="${height}"
    src="${fallback}"
    decoding="async" loading="lazy" />
</picture>`;
}

async function exportAll(msg) {
  const sizes = (msg.sizes || []).filter((n) => Number.isFinite(n) && n > 0).sort((a, b) => a - b);
  const scale = msg.scale > 0 ? msg.scale : 1;
  const png = !!msg.png;
  const items = msg.images || [];
  const results = [];
  let step = 0;

  for (const item of items) {
    const shape = found.get(item.id);
    if (!shape) continue;
    const fullW = Math.round(shape.width * scale);
    const fullH = Math.round(shape.height * scale);
    const widths = sizes.filter((w) => w < fullW).concat([fullW]);

    for (const w of widths) {
      const isFull = w === fullW;
      const s = isFull ? scale : w / shape.width;
      const stem = isFull ? item.base : `${item.base}-${w}`;
      const types = png ? ['webp', 'png'] : ['webp'];
      for (const type of types) {
        const bytes = await shape.export({ type, scale: s });
        penpot.ui.sendMessage({ type: 'file', path: `${IMAGES_DIR}${stem}.${type}`, bytes });
      }
    }
    results.push({
      base: item.base,
      width: fullW,
      height: fullH,
      html: pictureHTML(item.base, fullW, fullH, sizes, png),
    });
    step++;
    penpot.ui.sendMessage({ type: 'progress', done: step, total: items.length, name: item.base });
  }
  penpot.ui.sendMessage({ type: 'done', results });
}

penpot.ui.onMessage((msg) => {
  if (!msg || typeof msg !== 'object') return;
  if (msg.type === 'ready' || msg.type === 'scan') scan();
  else if (msg.type === 'export') {
    exportAll(msg).catch((e) => penpot.ui.sendMessage({ type: 'error', message: String((e && e.message) || e) }));
  }
});

penpot.on('selectionchange', scan);
