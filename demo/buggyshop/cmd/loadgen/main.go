// Command loadgen sends traffic to BuggyShop. With DATABASE_URL set it seeds
// the database first; otherwise the data must be fresh.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/gauriiiiiiiiiiii/InterLeave/demo/buggyshop"
	"github.com/gauriiiiiiiiiiii/InterLeave/demo/buggyshop/load"
)

func main() {
	url := flag.String("url", "http://localhost:8090", "base URL of the shop")
	versions := flag.String("versions", "v1,v2", "API versions to call")
	count := flag.Int("count", 20, "requests per endpoint and version")
	parallel := flag.Int("parallel", 4, "requests in flight")
	flag.Parse()
	if dsn := os.Getenv("DATABASE_URL"); dsn != "" {
		if err := seed(context.Background(), dsn); err != nil {
			log.Fatal(err)
		}
	}
	if err := load.Run(context.Background(), *url, strings.Split(*versions, ","), *count, *parallel); err != nil {
		log.Fatal(err)
	}
	log.Print("done, all requests succeeded")
}

func seed(ctx context.Context, dsn string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.PgConn().Exec(ctx, buggyshop.SeedSQL).ReadAll()
	return err
}
