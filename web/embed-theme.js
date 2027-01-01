// luminance reads any CSS colour's relative luminance off one drawn pixel.
function luminance(document, color) {
  const c = document.createElement('canvas');
  c.width = c.height = 1;
  const ctx = c.getContext('2d');
  ctx.fillStyle = color;
  ctx.fillRect(0, 0, 1, 1);
  const [r, g, b] = [...ctx.getImageData(0, 0, 1, 1).data].map((v) => {
    const s = v / 255;
    return s <= 0.04045 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
  });
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}
// Where black and white text contrast equally with a background.
const MID_LUMINANCE = 0.179;

// applyEmbedTheme puts the host's palette over style.css's tokens. embed.js has
// checked each colour is a literal one. A colour the host leaves out keeps
// loupe's own, in the light or dark set that goes with the host's background.
export function applyEmbedTheme(document, theme, { applyAppearance, appearance }) {
  const root = document.documentElement;
  const { bg, surface, border, fg, muted, accent } = theme || {};
  const tokens = {
    '--background-primary': bg,
    '--material-chrome': (surface || bg) && `color-mix(in srgb, ${surface || bg} 80%, transparent)`,
    '--background-secondary': surface,
    '--background-tertiary': surface,
    '--material-sheet': surface && `color-mix(in srgb, ${surface} 92%, transparent)`,
    '--separator': border,
    '--embed-edge': border,
    '--label-primary': fg,
    '--label-secondary': muted,
    '--embed-tint': accent,
    '--embed-on-tint': accent && (luminance(document, accent) > MID_LUMINANCE ? '#000' : '#fff'),
    '--fill-selected': accent && `color-mix(in srgb, ${accent} 14%, transparent)`,
  };
  for (const [name, value] of Object.entries(tokens)) {
    if (value) root.style.setProperty(name, value); else root.style.removeProperty(name);
  }
  // Not saved: the setting is the person's, for loupe's own pages.
  if (bg) applyAppearance(root, luminance(document, bg) > MID_LUMINANCE ? 'light' : 'dark');
  else if (fg) applyAppearance(root, luminance(document, fg) > MID_LUMINANCE ? 'dark' : 'light');
  else applyAppearance(root, appearance);
}
