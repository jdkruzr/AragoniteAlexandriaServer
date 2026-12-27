(() => {
 const form = document.getElementById("folder-policy");
 if (!form) return;
 const choices = document.getElementById("folder-choices");
 const boxes = [...choices.querySelectorAll("input")];
 const saved = new Set(boxes.filter(b => b.checked));
 const initial = form.elements.mode.value;
 const eligible = (mode, selected) => mode === "all" || (mode === "include") === selected;
 function refresh() {
   const mode = form.elements.mode.value;
   choices.disabled = mode === "all";
   let total = 0, added = 0;
   for (const box of boxes) {
     const parent = box.closest(".folder-row").parentElement.closest(".folder-row");
     const inherited = parent && parent.querySelector("input").checked;
     box.disabled = Boolean(inherited);
     box.checked = inherited || saved.has(box);
     box.closest(".folder-row").classList.toggle("inherited", box.disabled);
     if (box.initial === undefined) box.initial = eligible(initial, box.checked);
     if (eligible(mode, box.checked)) {
       total += Number(box.dataset.direct);
       if (!box.initial) added += Number(box.dataset.direct);
     }
   }
   document.getElementById("folder-count").value = total;
   document.getElementById("folder-added").value = added;
   form.querySelector("button").disabled = mode !== "all" && !saved.size;
 }
 form.addEventListener("change", ({target}) => {
   if (target.name === "folder") target.checked ? saved.add(target) : saved.delete(target);
   refresh();
 });
 refresh();
})();
