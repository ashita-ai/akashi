package storage

// BindingComparisonKeySQL implements model.Binding.ComparisonValueKey on a
// decision_bindings row aliased as b. Both PostgreSQL and SQLite must compare
// before LIMIT, so an equal value never crowds out an older disagreement.
const BindingComparisonKeySQL = `(CASE
    WHEN substr(b.value,1,2)='-.' AND substr(b.value,3,1) IN ('0','1','2','3','4','5','6','7','8','9')
        THEN '-.' || ltrim(b.value_key,'-.')
    WHEN substr(b.value,1,1) IN ('-','.') AND substr(b.value,2,1) IN ('0','1','2','3','4','5','6','7','8','9')
        THEN substr(b.value,1,1) || ltrim(b.value_key,'-.')
    ELSE b.value_key
END)`
