import * as React from 'react'

const MOBILE_BREAKPOINT = 768
const QUERY = `(max-width: ${MOBILE_BREAKPOINT - 1}px)`

function subscribe(onChange: () => void) {
  const mql = window.matchMedia(QUERY)
  mql.addEventListener('change', onChange)
  return () => mql.removeEventListener('change', onChange)
}

function isMobileNow() {
  return window.innerWidth < MOBILE_BREAKPOINT
}

// The server has no viewport, so it renders the desktop layout; the client
// switches on hydration if the window is narrow.
function isMobileOnServer() {
  return false
}

export function useIsMobile() {
  return React.useSyncExternalStore(subscribe, isMobileNow, isMobileOnServer)
}
