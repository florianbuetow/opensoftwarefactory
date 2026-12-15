# ok: python.no-sqlite-in-python
import json

# ruleid: python.no-sqlite-in-python
import sqlite3

# ruleid: python.no-sqlite-in-python
import sqlite3 as db

# ruleid: python.no-sqlite-in-python
import os, sqlite3

# ruleid: python.no-sqlite-in-python
from sqlite3 import connect

# ruleid: python.no-sqlite-in-python
from sqlite3 import Connection as SqliteConnection

# ruleid: python.no-sqlite-in-python
from sqlite3.dbapi2 import connect as db_connect

# ok: python.no-sqlite-in-python
ALLOWED_LITERALS = {"http", "sqlite3"}
