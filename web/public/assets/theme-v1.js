try {
  if (localStorage.getItem("unbottle.theme") === "light") document.documentElement.dataset.theme = "light";
} catch {
  document.documentElement.removeAttribute("data-theme");
}
