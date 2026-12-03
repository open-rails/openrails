package marks

var a = 1 /* want "no rule takes this exception" */ //openrails:nope why

var b = 2 /* want "needs a reason" */ //openrails:pull
