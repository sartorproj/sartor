import * as React from "react"
import { plural } from '@/lib/format'
import { cn } from '@/lib/utils'
import { Search, ArrowUpDown, ArrowUp, ArrowDown, Filter, X } from "lucide-react"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table"
import { Input } from "@/components/ui/input"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select"

export interface TableColumn<T> {
  key: string
  label: string
  sortable?: boolean
  render?: (item: T) => React.ReactNode
  filterable?: boolean
  filterOptions?: string[] // explicit filter options
  filterAllLabel?: string // the option that clears the filter; "All" and the plural of the label when unset
  getFilterValue?: (item: T) => string // function to get the filter value from item
  className?: string // applied to the header and every cell, e.g. to hide a column on narrow screens
}

interface DataTableProps<T> {
  data: T[]
  columns: TableColumn<T>[]
  searchable?: boolean
  searchPlaceholder?: string
  defaultSort?: { key: string; direction: 'asc' | 'desc' }
  onRowClick?: (item: T) => void
}

/** More rows than this make the page slow, so they come on request. */
const ROWS = 200

// eslint-disable-next-line @typescript-eslint/no-explicit-any
export function DataTable<T extends Record<string, any>>({
  data,
  columns,
  searchable = true,
  searchPlaceholder = 'Search...',
  defaultSort,
  onRowClick,
}: DataTableProps<T>) {
  const [searchTerm, setSearchTerm] = React.useState('')
  const [sortConfig, setSortConfig] = React.useState<{ key: string; direction: 'asc' | 'desc' } | null>(
    defaultSort || null
  )
  const [limit, setLimit] = React.useState(ROWS)
  const [filters, setFilters] = React.useState<Record<string, string>>({})

  // Get unique filter values for filterable columns
  const filterOptions = React.useMemo(() => {
    const options: Record<string, string[]> = {}
    columns.forEach(col => {
      if (col.filterable) {
        const values = new Set<string>()
        data.forEach(item => {
          const value = col.getFilterValue 
            ? col.getFilterValue(item) 
            : (col.key.includes('.') 
                // eslint-disable-next-line @typescript-eslint/no-explicit-any
                ? col.key.split('.').reduce((obj, key) => obj?.[key], item as any) 
                : item[col.key])
          if (value !== null && value !== undefined && value !== '') {
            values.add(String(value))
          }
        })
        options[col.key] = Array.from(values).sort()
      }
    })
    return options
  }, [data, columns])

  // Helper to extract text from React nodes for search
  const extractText = React.useCallback((node: React.ReactNode): string => {
    const extractTextRecursive = (n: React.ReactNode): string => {
      if (typeof n === 'string' || typeof n === 'number') {
        return String(n).toLowerCase()
      }
      if (React.isValidElement(n)) {
        const props = n.props as { children?: React.ReactNode }
        if (props?.children) {
          return extractTextRecursive(props.children)
        }
      }
      if (Array.isArray(n)) {
        return n.map(extractTextRecursive).join(' ')
      }
      return ''
    }
    return extractTextRecursive(node)
  }, [])

  const filteredAndSortedData = React.useMemo(() => {
    let filtered = [...data]

    // Apply column filters
    Object.entries(filters).forEach(([key, value]) => {
      if (value && value !== '__all__') {
        const col = columns.find(c => c.key === key)
        filtered = filtered.filter(item => {
          const itemValue = col?.getFilterValue 
            ? col.getFilterValue(item)
            : (key.includes('.') 
                // eslint-disable-next-line @typescript-eslint/no-explicit-any
                ? key.split('.').reduce((obj, k) => obj?.[k], item as any) 
                : item[key])
          return String(itemValue) === value
        })
      }
    })

    // Apply search - search on actual data values, not rendered components
    if (searchable && searchTerm) {
      const searchLower = searchTerm.toLowerCase()
      filtered = filtered.filter((item) => {
        // Search across all column keys
        return columns.some((col) => {
          const value = col.key.includes('.') 
            // eslint-disable-next-line @typescript-eslint/no-explicit-any
            ? col.key.split('.').reduce((obj, k) => obj?.[k], item as any) 
            : item[col.key]
          if (value === null || value === undefined) return false
          return String(value).toLowerCase().includes(searchLower)
        }) || 
        // Also search on rendered text for better UX
        columns.some((col) => {
          if (col.render) {
            const rendered = col.render(item)
            const text = extractText(rendered)
            return text.includes(searchLower)
          }
          return false
        })
      })
    }

    // Apply sorting
    if (sortConfig) {
      filtered.sort((a, b) => {
        const aValue = sortConfig.key.includes('.') 
          // eslint-disable-next-line @typescript-eslint/no-explicit-any
          ? sortConfig.key.split('.').reduce((obj, k) => obj?.[k], a as any) 
          : a[sortConfig.key]
        const bValue = sortConfig.key.includes('.') 
          // eslint-disable-next-line @typescript-eslint/no-explicit-any
          ? sortConfig.key.split('.').reduce((obj, k) => obj?.[k], b as any) 
          : b[sortConfig.key]
        
        if (aValue === bValue) return 0
        // Missing values stay last in both directions.
        if (aValue === undefined || aValue === null) return 1
        if (bValue === undefined || bValue === null) return -1

        const comparison = aValue < bValue ? -1 : 1
        return sortConfig.direction === 'asc' ? comparison : -comparison
      })
    }

    return filtered
  }, [data, searchTerm, sortConfig, columns, searchable, filters, extractText])

  const activeFilters = Object.entries(filters).filter(([, value]) => value && value !== '__all__')

  const clearFilter = (key: string) => {
    setFilters(prev => {
      const next = { ...prev }
      delete next[key]
      return next
    })
  }

  const clearAllFilters = () => {
    setFilters({})
  }

  const handleSort = (key: string) => {
    setSortConfig((current) => {
      if (current?.key === key) {
        return { key, direction: current.direction === 'asc' ? 'desc' : 'asc' }
      }
      return { key, direction: 'asc' }
    })
  }

  const getSortIcon = (columnKey: string) => {
    if (sortConfig?.key !== columnKey) {
      return <ArrowUpDown className="h-3 w-3 opacity-40" />
    }
    return sortConfig.direction === 'asc' ? (
      <ArrowUp className="h-3 w-3 text-foreground" />
    ) : (
      <ArrowDown className="h-3 w-3 text-foreground" />
    )
  }

  const filterableColumns = columns.filter(col => col.filterable)

  return (
    <div className="space-y-3">
      <div className="flex flex-wrap items-center gap-2">
        {searchable && (
          <div className="relative min-w-[200px] flex-1">
            <Search className="absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
            <Input
              type="text"
              placeholder={searchPlaceholder}
              value={searchTerm}
              onChange={(e) => setSearchTerm(e.target.value)}
              className="pl-8"
            />
          </div>
        )}
        
        {filterableColumns.map(col => (
          <Select
            key={col.key}
            value={filters[col.key] || '__all__'}
            onValueChange={(value) => setFilters(prev => ({ ...prev, [col.key]: value }))}
          >
            <SelectTrigger aria-label={col.label} className="w-[170px]">
              <Filter className="mr-1.5 h-3.5 w-3.5 text-muted-foreground" />
              <SelectValue placeholder={`Filter ${col.label}`} />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="__all__">{col.filterAllLabel ?? `All ${plural(col.label)}`}</SelectItem>
              {(col.filterOptions || filterOptions[col.key] || []).map(option => (
                <SelectItem key={option} value={option}>
                  {option}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        ))}
      </div>

      {activeFilters.length > 0 && (
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-xs text-muted-foreground">Active filters:</span>
          {activeFilters.map(([key, value]) => {
            const col = columns.find(c => c.key === key)
            return (
              <Badge key={key} variant="secondary" className="gap-1">
                {col?.label}: {value}
                <X 
                  className="w-3 h-3 cursor-pointer hover:text-destructive" 
                  onClick={() => clearFilter(key)} 
                />
              </Badge>
            )
          })}
          <Button variant="ghost" size="sm" onClick={clearAllFilters}>
            Clear all
          </Button>
        </div>
      )}

      <div className="overflow-hidden rounded-lg border border-border bg-card">
        <Table>
          <TableHeader>
            <TableRow>
              {columns.map((column) => (
                <TableHead
                  key={column.key}
                  className={cn(column.sortable && 'cursor-pointer select-none hover:text-foreground', column.className)}
                  aria-sort={sortConfig?.key === column.key ? (sortConfig.direction === 'asc' ? 'ascending' : 'descending') : undefined}
                  onClick={() => column.sortable && handleSort(column.key)}
                >
                  <div className="flex items-center gap-1.5">
                    {column.label}
                    {column.sortable && getSortIcon(column.key)}
                  </div>
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {filteredAndSortedData.length === 0 ? (
              <TableRow>
                <TableCell colSpan={columns.length} className="py-8 text-center text-muted-foreground">
                  No data found
                </TableCell>
              </TableRow>
            ) : (
              filteredAndSortedData.slice(0, limit).map((item, idx) => (
                <TableRow 
                  key={idx}
                  className={onRowClick ? 'cursor-pointer' : ''}
                  onClick={() => onRowClick?.(item)}
                >
                  {columns.map((column) => (
                    <TableCell key={column.key} className={column.className}>
                      {column.render ? column.render(item) : item[column.key]}
                    </TableCell>
                  ))}
                </TableRow>
              ))
            )}
          </TableBody>
        </Table>
        {filteredAndSortedData.length > limit && (
          <div className="border-t border-border px-3 py-2">
            <Button variant="ghost" size="sm" onClick={() => setLimit((n) => n + ROWS)}>
              Show {Math.min(ROWS, filteredAndSortedData.length - limit)} more of {filteredAndSortedData.length - limit}
            </Button>
          </div>
        )}
        <div className="border-t border-border bg-panel px-3 py-2 font-mono text-xs text-muted-foreground">
          {filteredAndSortedData.length} of {data.length} rows
          {sortConfig && ` · sorted by ${columns.find(c => c.key === sortConfig.key)?.label.toLowerCase() ?? sortConfig.key} ${sortConfig.direction === 'asc' ? '↑' : '↓'}`}
        </div>
      </div>
    </div>
  )
}
