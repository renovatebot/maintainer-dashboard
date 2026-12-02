package db

import _ "embed"

//go:embed schema.sql
var CreateTablesQuery string

// CollaboratorsQuery populates the `collaborators` table, and is applied after
// CreateTablesQuery
//
//go:embed collaborators.sql
var CollaboratorsQuery string
