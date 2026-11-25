// ANSI SGR colors become styled text nodes. Cursor controls and OSC commands
// are discarded; log content is never interpreted as HTML or links.
function ansiLogSegments(text) {
  text = String(text || '');
  const palette = ['#1b1f23', '#e06c75', '#98c379', '#e5c07b', '#61afef', '#c678dd', '#56b6c2', '#dcdfe4', '#7f848e', '#ff7a85', '#b4e88d', '#ffe099', '#80bfff', '#df9bff', '#80d8df', '#ffffff'];
  const segments = [];
  let style = {}, offset = 0;
  const add = value => {
    const clean = value.replace(/\r\n?/g, '\n').replace(/[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]/g, '');
    if (clean) segments.push({text: clean, style: {...style}});
  };
  const color = index => {
    if (index < 16) return palette[index];
    if (index >= 232) { const level = 8 + (index - 232) * 10; return `rgb(${level}, ${level}, ${level})`; }
    const cube = index - 16, levels = [0, 95, 135, 175, 215, 255];
    return `rgb(${levels[Math.floor(cube / 36)]}, ${levels[Math.floor(cube / 6) % 6]}, ${levels[cube % 6]})`;
  };
  const controls = /\x1b\][\s\S]*?(?:\x07|\x1b\\)|\x1b\[[0-?]*[ -/]*[@-~]|\x1b[@-_]/g;
  for (const match of String(text || '').matchAll(controls)) {
    add(text.slice(offset, match.index)); offset = match.index + match[0].length;
    if (!/^\x1b\[[\d;]*m$/.test(match[0])) continue;
    const codes = match[0].slice(2, -1).split(';').map(value => Number(value || 0));
    for (let i = 0; i < codes.length; i++) {
      const code = codes[i];
      if (code === 0) style = {};
      else if (code === 1) style.fontWeight = '700';
      else if (code === 2) style.opacity = '0.65';
      else if (code === 3) style.fontStyle = 'italic';
      else if (code === 4) style.textDecoration = 'underline';
      else if (code === 22) { delete style.fontWeight; delete style.opacity; }
      else if (code === 23) delete style.fontStyle;
      else if (code === 24) delete style.textDecoration;
      else if (code === 39) delete style.color;
      else if (code === 49) delete style.backgroundColor;
      else if (code >= 30 && code <= 37) style.color = palette[code - 30];
      else if (code >= 40 && code <= 47) style.backgroundColor = palette[code - 40];
      else if (code >= 90 && code <= 97) style.color = palette[code - 90 + 8];
      else if (code >= 100 && code <= 107) style.backgroundColor = palette[code - 100 + 8];
      else if (code === 38 || code === 48) {
        const property = code === 38 ? 'color' : 'backgroundColor';
        const valid = values => values.every(value => Number.isInteger(value) && value >= 0 && value <= 255);
        if (codes[i + 1] === 5 && valid([codes[i + 2]])) { style[property] = color(codes[i + 2]); i += 2; }
        else if (codes[i + 1] === 2 && valid(codes.slice(i + 2, i + 5)) && codes.length >= i + 5) { style[property] = `rgb(${codes[i + 2]}, ${codes[i + 3]}, ${codes[i + 4]})`; i += 4; }
      }
    }
  }
  add(String(text || '').slice(offset));
  return segments;
}

window.renderAgentBuildLog = (host, text) => {
  const fragment = document.createDocumentFragment();
  for (const segment of ansiLogSegments(text)) {
    if (!Object.keys(segment.style).length) fragment.append(document.createTextNode(segment.text));
    else {
      const span = document.createElement('span'); span.textContent = segment.text;
      Object.assign(span.style, segment.style); fragment.append(span);
    }
  }
  host.replaceChildren(fragment);
};
