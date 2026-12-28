'use strict';

// While a check runs, this fetches the page again and replaces only what is different. That way
// the attention goes to the row that changes.
const swap = (old, fresh) => {
  if (old.outerHTML !== fresh.outerHTML) old.replaceWith(fresh);
};

const level = (row) => row.className.replace(' new', '');

// Only parts of a row are replaced, so an open explanation stays open.
const updateRow = (old, fresh) => {
  old.className = fresh.className;
  for (const part of ['.lamp', '.says', '.found']) swap(old.querySelector(part), fresh.querySelector(part));
};

const updateList = (old, fresh) => {
  const before = [...old.querySelectorAll('li[data-name]')];
  const after = [...fresh.querySelectorAll('li[data-name]')];
  const [was, is] = [old, fresh].map((list) => list.querySelector('summary'));
  const same = was?.textContent === is?.textContent && before.length === after.length && before.every((row, i) => row.dataset.name === after[i].dataset.name);
  const levels = new Map(before.map((row) => [row.dataset.name, level(row)]));
  for (const row of after) if (levels.get(row.dataset.name) !== level(row)) row.classList.add('new');
  if (same) before.forEach((row, i) => updateRow(row, after[i]));
  else {
    if (was && is) is.parentElement.open = was.parentElement.open;
    const again = (used) => used && (used === was ? is : fresh.querySelector(`.help[aria-label="${used.ariaLabel}"]`));
    const focused = old.contains(document.activeElement) && again(document.activeElement);
    const reading = CSS.supports('selector(:popover-open)') && again(old.querySelector('.help:has(+ :popover-open)'));
    old.replaceWith(fresh);
    if (focused) (focused.checkVisibility() ? focused : is).focus();
    if (reading && reading.checkVisibility()) reading.click();
  }
};

const refresh = async () => {
  try {
    const response = await fetch('/', { signal: AbortSignal.timeout(5000) });
    if (!response.ok) throw new Error(response.status);
    const page = new DOMParser().parseFromString(await response.text(), 'text/html');
    for (const id of ['controls', 'verdict', 'other', 'more']) swap(document.getElementById(id), page.getElementById(id));
    updateList(document.getElementById('list'), page.getElementById('list'));
    if (page.body.dataset.busy) document.body.dataset.busy = page.body.dataset.busy;
    else delete document.body.dataset.busy;
    document.getElementById('stale').hidden = true;
  } catch { // the PC can be too busy to answer
    document.getElementById('stale').hidden = false;
  }
  if (document.body.dataset.busy) setTimeout(refresh, Number(document.body.dataset.busy));
};

if (document.body.dataset.busy) setTimeout(refresh, 250);
