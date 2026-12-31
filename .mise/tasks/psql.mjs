#!/usr/bin/env node
//MISE description="Open interactive psql shell against local PG18 (ROLE=postgres|role_admin_ro|role_app_tenant|...)"
import { composeFiles, openPsql } from "../lib/stack.mjs";

await openPsql(composeFiles);
