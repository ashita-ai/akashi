export function ListFilter({ label, value, options, onChange }: {
  label: string;
  value: string;
  options: [string, string][];
  onChange: (value: string) => void;
}) {
  return (
    <label className="min-w-0 space-y-1 text-xs font-medium text-muted-foreground">
      <span>{label}</span>
      <select className="block h-9 w-full truncate rounded-md border bg-background px-2 text-sm font-normal text-foreground focus-visible:ring-2 focus-visible:ring-ring"
        value={value} onChange={(e) => onChange(e.target.value)}>
        {value && !options.some(([v]) => v === value) && <option value={value}>{value}</option>}
        {options.map(([key, name]) => <option key={key} value={key}>{name}</option>)}
      </select>
    </label>
  );
}

export function facetOptions(all: string, values?: string[]): [string, string][] {
  return [["", all], ...(values ?? []).filter(Boolean).map((v): [string, string] => [v, v])];
}
