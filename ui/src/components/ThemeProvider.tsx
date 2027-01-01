import { createContext, useContext, useEffect, useState } from "react"

export type Theme = "dark" | "light" | "system"

/** public/theme.js reads it too. */
const STORAGE_KEY = "sartor-ui-theme"

interface ThemeState {
  theme: Theme
  setTheme: (theme: Theme) => void
}

const ThemeContext = createContext<ThemeState>({ theme: "system", setTheme: () => {} })

/** What the user picked; else, and when the browser keeps nothing, what the system has. */
function savedTheme(): Theme {
  try {
    const saved = localStorage.getItem(STORAGE_KEY)
    return saved === "dark" || saved === "light" ? saved : "system"
  } catch {
    return "system"
  }
}

export function ThemeProvider({ children }: { children: React.ReactNode }) {
  const [theme, setTheme] = useState<Theme>(savedTheme)

  useEffect(() => {
    const system = window.matchMedia("(prefers-color-scheme: dark)")
    const apply = () => {
      const dark = theme === "dark" || (theme === "system" && system.matches)
      document.documentElement.classList.toggle("dark", dark)
      document.documentElement.classList.toggle("light", !dark)
    }
    apply()
    if (theme !== "system") return
    system.addEventListener("change", apply)
    return () => system.removeEventListener("change", apply)
  }, [theme])

  const pick = (next: Theme) => {
    setTheme(next)
    try {
      localStorage.setItem(STORAGE_KEY, next)
    } catch {
      // It then only lasts until the page is loaded again.
    }
  }

  return <ThemeContext value={{ theme, setTheme: pick }}>{children}</ThemeContext>
}

// eslint-disable-next-line react-refresh/only-export-components
export const useTheme = () => useContext(ThemeContext)
