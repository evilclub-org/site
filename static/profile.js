// The profile page's picture: it changes as soon as you pick something.
//  - Picking an axolotl shows it in the picture straight away (saved with the form, as before).
//  - Choosing a photo uploads it at once. The browser first crops it square and shrinks it
//    to 512 px, so big phone photos send in a blink, and formats the server can't read
//    (WebP; HEIC on iPhones) still work wherever the browser can show them.
// Without JS the form works the plain way: choose, then press upload.
(() => {
  "use strict";
  const pic = document.querySelector("img.pic");
  const form = document.querySelector("form.pic-upload");
  if (!pic) return;

  // the axolotl: copy the picked one's drawing into the picture
  for (const radio of document.querySelectorAll(".avatar-pick input[type=radio]")) {
    radio.addEventListener("change", () => {
      const svg = radio.closest(".avatar-pick")?.querySelector("svg");
      if (!svg) return;
      const xml = new XMLSerializer().serializeToString(svg);
      pic.src = "data:image/svg+xml;charset=utf-8," + encodeURIComponent(xml);
    });
  }

  if (!form) return;
  const input = form.querySelector("input[type=file]");
  const send = form.querySelector(".pic-send");
  const hint = document.querySelector(".pic-hint");
  if (send) send.style.display = "none"; // picking is enough (the kit's button style would beat hidden)

  input.addEventListener("change", async () => {
    const file = input.files && input.files[0];
    if (!file) return;
    if (hint) hint.textContent = "uploading…";
    try {
      const small = await squareDown(file, 512);
      pic.src = URL.createObjectURL(small);
      const dt = new DataTransfer();
      dt.items.add(new File([small], "picture.png", { type: "image/png" }));
      input.files = dt.files;
    } catch {
      // The browser can't draw it either: send the original, and the server says what's wrong.
    }
    form.submit();
  });

  // squareDown crops the middle square and shrinks it to at most size, as a PNG.
  function squareDown(file, size) {
    return new Promise((resolve, reject) => {
      const url = URL.createObjectURL(file);
      const img = new Image();
      img.onload = () => {
        URL.revokeObjectURL(url);
        const side = Math.min(img.naturalWidth, img.naturalHeight);
        if (!side) return reject(new Error("empty image"));
        const out = Math.min(side, size);
        const c = document.createElement("canvas");
        c.width = c.height = out;
        const g = c.getContext("2d");
        g.imageSmoothingQuality = "high";
        g.drawImage(img, (img.naturalWidth - side) / 2, (img.naturalHeight - side) / 2, side, side, 0, 0, out, out);
        c.toBlob((b) => (b ? resolve(b) : reject(new Error("no blob"))), "image/png");
      };
      img.onerror = () => { URL.revokeObjectURL(url); reject(new Error("can't draw it")); };
      img.src = url;
    });
  }
})();
