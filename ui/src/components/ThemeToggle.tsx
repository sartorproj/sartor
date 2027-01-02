import { Monitor, Moon, Sun } from "lucide-react"
import { cn } from "@/lib/utils"
import { useTheme, type Theme } from "./ThemeProvider"

const THEMES: Array<{ value: Theme; label: string; icon: typeof Sun }> = [
  { value: "system", label: "As the system", icon: Monitor },
  { value: "light", label: "Light", icon: Sun },
  { value: "dark", label: "Dark", icon: Moon },
]

function nextTheme(current: Theme): Theme {
  const i = THEMES.findIndex((t) => t.value === current)
  return THEMES[(i + 1) % THEMES.length].value
}

export function ThemeToggle({ compact = false }: { compact?: boolean }) {
  const { theme, setTheme } = useTheme()
  if (compact) {
    const { label, icon: Icon } = THEMES.find((t) => t.value === theme) ?? THEMES[0]
    return (
      <button
        type="button"
        aria-label={label}
        title={label}
        onClick={() => setTheme(nextTheme(theme))}
        className="mx-auto grid size-8 place-items-center rounded-md text-muted-foreground hover:bg-hover hover:text-foreground focus-visible:outline-2 focus-visible:outline-ring pointer-coarse:size-11"
      >
        <Icon aria-hidden className="size-4" />
      </button>
    )
  }
  return (
    <div role="group" aria-label="Theme" className="flex w-full max-w-full rounded-md border border-border p-0.5">
      {THEMES.map(({ value, label, icon: Icon }) => (
        <button
          key={value}
          type="button"
          aria-label={label}
          aria-pressed={theme === value}
          title={label}
          onClick={() => setTheme(value)}
          className={cn(
            "grid min-w-0 flex-1 place-items-center rounded py-1 focus-visible:outline-2 focus-visible:outline-ring pointer-coarse:min-h-11",
            theme === value ? "bg-accent text-foreground" : "text-muted-foreground hover:text-foreground"
          )}
        >
          <Icon aria-hidden className="size-3.5" />
        </button>
      ))}
    </div>
  )
}