package db_test

import (
 "context"
 "database/sql"
 "path/filepath"
 "testing"
 "github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestDownloadHistoryPublicationEvidenceMigrationAndPersistence(t *testing.T){
 ctx:=context.Background();path:=filepath.Join(t.TempDir(),"history.db")
 raw,err:=sql.Open("sqlite",path);if err!=nil{t.Fatal(err)}
 _,err=raw.Exec(`CREATE TABLE downloadhistory(id INTEGER PRIMARY KEY AUTOINCREMENT,path VARCHAR,type VARCHAR,title VARCHAR,year VARCHAR,tmdbid INTEGER,seasons VARCHAR,episodes VARCHAR,image VARCHAR,poster VARCHAR,downloader VARCHAR,download_hash VARCHAR,torrent_name VARCHAR,torrent_description VARCHAR,torrent_site VARCHAR,username VARCHAR,channel VARCHAR,date VARCHAR,subscribe_id INTEGER); INSERT INTO downloadhistory(title,download_hash,torrent_name,date) VALUES('Existing','old-hash','Original release','2024-01-01')`)
 if err!=nil{t.Fatal(err)};_ =raw.Close()
 cfg:=db.Config{Type:"sqlite",SQLitePath:path}
 d,err:=db.Open(ctx,cfg);if err!=nil{t.Fatal(err)}
 id,err:=d.InsertDownloadHistory(ctx,&db.DownloadHistoryRow{Title:"Series",TMDBID:42,DownloadHash:"new-hash",TorrentName:"Series E13",TorrentDescription:"original subtitle",TorrentPublishDate:"2024-07-01T00:00:00Z",Seasons:"S02",Episodes:"E01"})
 if err!=nil || id<=0{t.Fatalf("insert provenance: id=%d err=%v",id,err)}
 rows,err:=d.GetDownloadHistoryByHashes(ctx,[]string{"old-hash","new-hash"})
 if err!=nil{t.Fatal(err)}
 if rows["old-hash"].TorrentName!="Original release" || rows["old-hash"].TorrentPublishDate!=""{t.Fatalf("old evidence was fabricated or destroyed: %+v",rows["old-hash"])}
 if rows["new-hash"].TorrentPublishDate!="2024-07-01T00:00:00Z" || rows["new-hash"].Episodes!="E01"{t.Fatalf("new evidence lost: %+v",rows["new-hash"])}
 _ =d.Close()
 reopened,err:=db.Open(ctx,cfg);if err!=nil{t.Fatalf("idempotent migration: %v",err)};defer reopened.Close()
 list,err:=reopened.ListDownloadHistory(ctx,1,10);if err!=nil{t.Fatal(err)}
 found:=false;for _,row:=range list{if row.ID==id{found=true;if row.TorrentPublishDate!="2024-07-01T00:00:00Z" || row.TorrentDescription!="original subtitle"{t.Fatalf("reopened evidence lost: %+v",row)}}}
 if !found{t.Fatal("persisted download missing after reopen")}
}
