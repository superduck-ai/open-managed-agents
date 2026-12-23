export function resetConsoleScroll() {
  document.querySelectorAll<HTMLElement>('[data-slot="sidebar-inset"]').forEach((element) => {
    element.scrollTop = 0;
  });
}
